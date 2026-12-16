package work

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

const containerSandboxWorkDir = "/work"

type sandboxWorkspaceStatus struct {
	Repos               []repoGitStatus
	ControlFilesDirty   bool
	ChangedControlFiles []string
	ControlFilesError   string
}

func formatSandboxErrMessage(prefix string, err error, stderrText string) string {
	errText := strings.TrimSpace(stderrText)
	if errText != "" {
		return fmt.Sprintf("%s: %v: %s", prefix, err, errText)
	}
	return fmt.Sprintf("%s: %v", prefix, err)
}

func isSandboxRuntimeError(err error, stderrText string) bool {
	if err == nil {
		return false
	}
	if cliErr, ok := extractCLIError(err); ok {
		return cliErr.ExitCode == ExitRuntimeUnavailable
	}
	var exitErr ExitError
	if errors.As(err, &exitErr) && exitErr.Code == 125 {
		return true
	}
	if errors.Is(err, exec.ErrNotFound) {
		return true
	}
	lower := strings.ToLower(err.Error() + " " + stderrText)
	for _, needle := range []string{
		"no such image",
		"unable to find image",
		"pull access denied",
		"cannot connect to the docker daemon",
		"docker daemon",
		"is the docker daemon running",
		"container system",
		"runtime unavailable",
		"permission denied while trying to connect to the docker",
		"oci runtime",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func classifySandboxEphemeralError(prefix string, err error, stderrText string, runtimeOnly bool) error {
	if err == nil {
		return nil
	}
	msg := formatSandboxErrMessage(prefix, err, stderrText)
	if cliErr, ok := extractCLIError(err); ok {
		return newCLIError(cliErr.ExitCode, cliErr.Code, msg, err)
	}
	if isSandboxRuntimeError(err, stderrText) {
		return newCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, msg, err)
	}
	if runtimeOnly {
		var exitErr ExitError
		if errors.As(err, &exitErr) && (exitErr.Code == 125 || exitErr.Code == 126 || exitErr.Code == 127) {
			return newCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, msg, err)
		}
	}
	return newCLIError(ExitInternal, ErrCodeInternal, msg, err)
}

func randomSandboxBoundary() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "WORK_BOUNDARY_" + hex.EncodeToString(b[:]), nil
}

func newAirgappedInspectSpec(rt containerRuntime, image string, workspacePath string, command []string) containerEphemeralSpec {
	var user string
	if rt != nil {
		user = containerUserForOS(rt.Name(), runtime.GOOS, os.Getuid(), os.Getgid())
	}
	return containerEphemeralSpec{
		Image:        image,
		User:         user,
		Network:      networkNone,
		ReadOnlyRoot: true,
		PidsLimit:    defaultPidsLimit,
		Mounts: []mountSpec{
			{Source: workspacePath, Target: containerSandboxWorkDir, ReadOnly: true},
		},
		Env: []string{
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_ATTR_NOSYSTEM=1",
			"GIT_TERMINAL_PROMPT=0",
		},
		Command: command,
	}
}

func sandboxRepoRelPath(session sessionRecord, repo attachedRepo) string {
	if session.WorkspaceMode == workspaceModeWorktree {
		return "."
	}
	cleaned := path.Clean(filepath.ToSlash(strings.TrimSpace(repo.Name)))
	if cleaned == "" || cleaned == "." {
		return "."
	}
	return cleaned
}

// sandboxInspectScript inspects every attached repository plus optional
// detached .work/control.git inside an airgapped, read-only container with zero
// tmpfs mounts. Arguments:
//
//	$1 = random boundary token
//	$2 = "1" to inspect .work/control.git, "0" otherwise
//	$3.. = pairs of (repoRelPath, baseCommit)
const sandboxInspectScript = `
set -u
exec 3>&1
BOUNDARY="$1"
CHECK_CONTROL="$2"
shift 2

emit_field() {
	printf '%s:FIELD:%s\n' "$BOUNDARY" "$1"
}

git_ro() {
	git -c safe.directory='*' -c core.hooksPath=/dev/null -c core.fsmonitor=false -c core.sshCommand=false --no-optional-locks "$@"
}

if [ "$CHECK_CONTROL" = "1" ]; then
	printf '%s:SECTION:CONTROL\n' "$BOUNDARY"
	if [ ! -d /work/.work/control.git ]; then
		emit_field "err"
		printf 'control-files git metadata missing at .work/control.git\n'
		printf '%s:END\n' "$BOUNDARY"
	else
		emit_field "porcelain"
		CTL_ERR=$(git_ro -c core.excludesFile=/dev/null --git-dir=/work/.work/control.git --work-tree=/work status --porcelain=v1 -z --untracked-files=all -- . ':!.work' 2>&1 1>&3)
		CTL_RC=$?
		printf '\n'
		emit_field "stderr"
		printf '%s\n' "$CTL_ERR"
		emit_field "rc"
		printf '%s\n' "$CTL_RC"
		printf '%s:END\n' "$BOUNDARY"
	fi
fi

while [ "$#" -ge 2 ]; do
	REL="$1"
	BASE="$2"
	shift 2
	if [ "$REL" = "." ]; then
		DIR="/work"
	else
		DIR="/work/$REL"
	fi
	printf '%s:SECTION:REPO:%s\n' "$BOUNDARY" "$REL"
	if [ ! -d "$DIR" ]; then
		emit_field "err"
		printf 'repository directory missing: %s\n' "$REL"
		printf '%s:END\n' "$BOUNDARY"
		continue
	fi
	BRANCH=$(git_ro -C "$DIR" branch --show-current 2>/dev/null || true)
	HEAD_SHA=$(git_ro -C "$DIR" rev-parse HEAD 2>/dev/null || true)
	AB=""
	if AB_UP=$(git_ro -C "$DIR" rev-list --left-right --count '@{u}...HEAD' 2>/dev/null); then
		AB="$AB_UP"
	elif [ -n "$BASE" ]; then
		AB=$(git_ro -C "$DIR" rev-list --left-right --count "${BASE}...HEAD" 2>/dev/null || true)
	fi
	emit_field "branch"
	printf '%s\n' "$BRANCH"
	emit_field "head"
	printf '%s\n' "$HEAD_SHA"
	emit_field "ab"
	printf '%s\n' "$AB"
	emit_field "porcelain"
	ERR=$(git_ro -C "$DIR" status --porcelain=v1 -z --untracked-files=normal 2>&1 1>&3)
	RC=$?
	printf '\n'
	emit_field "stderr"
	printf '%s\n' "$ERR"
	emit_field "rc"
	printf '%s\n' "$RC"
	printf '%s:END\n' "$BOUNDARY"
done
`

// inspectSessionWorkspaceInSandbox runs ONE airgapped read-only ephemeral
// container to inspect Git status for all attached repositories and (for
// whole-workspace sessions) detached .work/control.git. Host git never runs on
// <session>/workspace.
func inspectSessionWorkspaceInSandbox(
	ctx context.Context,
	rt containerRuntime,
	image string,
	session sessionRecord,
) (sandboxWorkspaceStatus, error) {
	sessionRepos := sessionReposForSnapshot(session)
	checkControl := session.WorkspaceMode == workspaceModeWorkspace
	if len(sessionRepos) == 0 && !checkControl {
		return sandboxWorkspaceStatus{Repos: []repoGitStatus{}}, nil
	}
	if rt == nil {
		return sandboxWorkspaceStatus{}, newCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, "container runtime is required to inspect session workspace", nil)
	}
	if _, err := os.Stat(session.RepoPath); err != nil {
		return sandboxWorkspaceStatus{}, err
	}

	boundary, err := randomSandboxBoundary()
	if err != nil {
		return sandboxWorkspaceStatus{}, err
	}

	controlFlag := "0"
	if checkControl {
		controlFlag = "1"
	}
	cmdArgs := make([]string, 0, 5+len(sessionRepos)*2)
	cmdArgs = append(cmdArgs, "/bin/sh", "-c", sandboxInspectScript, "work-inspect", boundary, controlFlag)
	repoByRel := make(map[string]attachedRepo, len(sessionRepos))
	relOrder := make([]string, 0, len(sessionRepos))
	for _, repo := range sessionRepos {
		rel := sandboxRepoRelPath(session, repo)
		base := strings.TrimSpace(repo.BaseCommit)
		if base == "" {
			base = strings.TrimSpace(session.BaseCommit)
		}
		cmdArgs = append(cmdArgs, rel, base)
		repoByRel[rel] = repo
		relOrder = append(relOrder, rel)
	}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	spec := newAirgappedInspectSpec(rt, image, session.RepoPath, cmdArgs)
	if err := rt.RunEphemeral(ctx, spec, &stdout, &stderr); err != nil {
		return sandboxWorkspaceStatus{}, classifySandboxEphemeralError("sandbox git inspect failed", err, stderr.String(), true)
	}

	return parseSandboxInspectOutput(stdout.String(), boundary, session, relOrder, repoByRel), nil
}

func parseSandboxInspectOutput(
	raw string,
	boundary string,
	session sessionRecord,
	relOrder []string,
	repoByRel map[string]attachedRepo,
) sandboxWorkspaceStatus {
	var out sandboxWorkspaceStatus
	statusByRel := make(map[string]repoGitStatus, len(relOrder))
	sawControl := false

	sections := strings.Split(raw, boundary+":SECTION:")
	for _, sec := range sections[1:] {
		endIdx := strings.Index(sec, "\n"+boundary+":END")
		if endIdx >= 0 {
			sec = sec[:endIdx]
		}
		header, body, _ := strings.Cut(sec, "\n")
		switch {
		case header == "CONTROL":
			sawControl = true
			fields := parseSandboxFields(body, boundary)
			if errMsg := strings.TrimSpace(fields["err"]); errMsg != "" {
				out.ControlFilesError = errMsg
				continue
			}
			rc := strings.TrimSpace(fields["rc"])
			porcelain := fields["porcelain"]
			if rc != "0" {
				errMsg := strings.TrimSpace(fields["stderr"])
				if errMsg == "" {
					errMsg = "git status failed for control-files in sandbox"
				}
				out.ControlFilesError = errMsg
			} else {
				staged, unstaged, untracked, changed := parsePorcelainZ(porcelain)
				filtered := filterOutAttachedRepoPaths(changed, session.AttachedRepos)
				if len(filtered) > 0 || (staged+unstaged+untracked > 0 && len(changed) == 0) {
					out.ControlFilesDirty = true
					out.ChangedControlFiles = filtered
				}
			}
		case strings.HasPrefix(header, "REPO:"):
			rel := strings.TrimPrefix(header, "REPO:")
			repo, ok := repoByRel[rel]
			if !ok {
				continue
			}
			fields := parseSandboxFields(body, boundary)
			st := repoGitStatus{
				Name:         repo.Name,
				Branch:       repo.Branch,
				BaseCommit:   repo.BaseCommit,
				Status:       repoStatusUnknown,
				ChangedFiles: []string{},
			}
			if st.BaseCommit == "" {
				st.BaseCommit = session.BaseCommit
			}
			if errMsg := strings.TrimSpace(fields["err"]); errMsg != "" {
				st.InspectionError = errMsg
				statusByRel[rel] = st
				continue
			}
			if strings.TrimSpace(fields["rc"]) != "0" {
				st.InspectionError = strings.TrimSpace(fields["stderr"])
				if st.InspectionError == "" {
					st.InspectionError = "git status failed in sandbox"
				}
				statusByRel[rel] = st
				continue
			}
			st.Branch = strings.TrimSpace(fields["branch"])
			st.HeadCommit = strings.TrimSpace(fields["head"])
			if behind, ahead, okAB := parseAheadBehindOutput(fields["ab"]); okAB {
				st.Behind = behind
				st.Ahead = ahead
			}
			staged, unstaged, untracked, changed := parsePorcelainZ(fields["porcelain"])
			st.Staged = staged
			st.Unstaged = unstaged
			st.Untracked = untracked
			st.Dirty = staged > 0 || unstaged > 0 || untracked > 0
			if st.Dirty {
				st.Status = repoStatusDirty
			} else {
				st.Status = repoStatusClean
			}
			st.ChangedFiles = changed
			statusByRel[rel] = st
		}
	}

	if session.WorkspaceMode == workspaceModeWorkspace && !sawControl {
		out.ControlFilesError = "no control-files status output from sandbox inspector"
	}

	out.Repos = make([]repoGitStatus, 0, len(relOrder))
	for _, rel := range relOrder {
		if st, ok := statusByRel[rel]; ok {
			out.Repos = append(out.Repos, st)
			continue
		}
		repo := repoByRel[rel]
		out.Repos = append(out.Repos, repoGitStatus{
			Name:            repo.Name,
			Branch:          repo.Branch,
			BaseCommit:      repo.BaseCommit,
			Status:          repoStatusUnknown,
			ChangedFiles:    []string{},
			InspectionError: "no status output from sandbox inspector",
		})
	}
	return out
}

func parseSandboxFields(body string, boundary string) map[string]string {
	fields := make(map[string]string)
	marker := boundary + ":FIELD:"
	parts := strings.Split(body, marker)
	for _, part := range parts[1:] {
		name, val, ok := strings.Cut(part, "\n")
		if !ok {
			continue
		}
		fields[strings.TrimSpace(name)] = strings.TrimSuffix(val, "\n")
	}
	return fields
}

func filterOutAttachedRepoPaths(paths []string, attached []attachedRepo) []string {
	if len(paths) == 0 {
		return nil
	}
	var prefixes []string
	for _, r := range attached {
		clean := path.Clean(filepath.ToSlash(strings.TrimSpace(r.Name)))
		if clean != "" && clean != "." {
			prefixes = append(prefixes, clean)
		}
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		cleanP := path.Clean(filepath.ToSlash(strings.TrimSpace(p)))
		if cleanP == ".work" || strings.HasPrefix(cleanP, ".work/") {
			continue
		}
		skip := false
		for _, pref := range prefixes {
			if cleanP == pref || strings.HasPrefix(cleanP, pref+"/") {
				skip = true
				break
			}
		}
		if !skip {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// sandboxDiffScript computes git diff [--stat] for all requested repositories
// plus optional detached .work/control.git in ONE airgapped read-only container.
const sandboxDiffScript = `
set -u
exec 3>&1
BOUNDARY="$1"
STAT_ONLY="$2"
CHECK_CONTROL="$3"
shift 3

emit_field() {
	printf '%s:FIELD:%s\n' "$BOUNDARY" "$1"
}

git_ro() {
	git -c safe.directory='*' -c core.hooksPath=/dev/null -c core.fsmonitor=false -c core.sshCommand=false --no-optional-locks "$@"
}

if [ "$CHECK_CONTROL" = "1" ]; then
	printf '%s:SECTION:CONTROL\n' "$BOUNDARY"
	if [ ! -d /work/.work/control.git ]; then
		emit_field "err"
		printf 'control-files git metadata missing at .work/control.git\n'
		printf '%s:END\n' "$BOUNDARY"
	else
		emit_field "stat"
		DIFF_ERR=$(git_ro -c core.excludesFile=/dev/null --git-dir=/work/.work/control.git --work-tree=/work diff --no-color --no-ext-diff --no-textconv --stat HEAD -- . ':!.work' 2>&1 1>&3)
		RC=$?
		printf '\n'
		emit_field "diff"
		if [ "$RC" = "0" ] && [ "$STAT_ONLY" != "1" ]; then
			DIFF_ERR=$(git_ro -c core.excludesFile=/dev/null --git-dir=/work/.work/control.git --work-tree=/work diff --no-color --no-ext-diff --no-textconv HEAD -- . ':!.work' 2>&1 1>&3)
			RC=$?
		fi
		printf '\n'
		emit_field "stderr"
		printf '%s\n' "$DIFF_ERR"
		emit_field "rc"
		printf '%s\n' "$RC"
		emit_field "porcelain"
		PORC_ERR=$(git_ro -c core.excludesFile=/dev/null --git-dir=/work/.work/control.git --work-tree=/work status --porcelain=v1 -z --untracked-files=all -- . ':!.work' 2>&1 1>&3)
		PORC_RC=$?
		printf '\n'
		emit_field "porcelain_stderr"
		printf '%s\n' "$PORC_ERR"
		emit_field "porcelain_rc"
		printf '%s\n' "$PORC_RC"
		printf '%s:END\n' "$BOUNDARY"
	fi
fi

while [ "$#" -ge 2 ]; do
	REL="$1"
	BASE="$2"
	shift 2
	if [ "$REL" = "." ]; then
		DIR="/work"
	else
		DIR="/work/$REL"
	fi
	if [ -z "$BASE" ]; then
		BASE="HEAD"
	fi
	printf '%s:SECTION:REPO:%s\n' "$BOUNDARY" "$REL"
	if [ ! -d "$DIR" ]; then
		emit_field "err"
		printf 'repository directory missing: %s\n' "$REL"
		printf '%s:END\n' "$BOUNDARY"
		continue
	fi
	BRANCH=$(git_ro -C "$DIR" branch --show-current 2>/dev/null || true)
	emit_field "branch"
	printf '%s\n' "$BRANCH"
	emit_field "stat"
	DIFF_ERR=$(git_ro -C "$DIR" diff --no-color --no-ext-diff --no-textconv --ignore-submodules=dirty --submodule=short --stat "$BASE" 2>&1 1>&3)
	RC=$?
	printf '\n'
	emit_field "diff"
	if [ "$RC" = "0" ] && [ "$STAT_ONLY" != "1" ]; then
		DIFF_ERR=$(git_ro -C "$DIR" diff --no-color --no-ext-diff --no-textconv --ignore-submodules=dirty --submodule=short "$BASE" 2>&1 1>&3)
		RC=$?
	fi
	printf '\n'
	emit_field "stderr"
	printf '%s\n' "$DIFF_ERR"
	emit_field "rc"
	printf '%s\n' "$RC"
	printf '%s:END\n' "$BOUNDARY"
done
`

func diffSessionWorkspaceInSandbox(
	ctx context.Context,
	rt containerRuntime,
	image string,
	session sessionRecord,
	selectedRepos []attachedRepo,
	includeControl bool,
	statOnly bool,
) (map[string]repoDiffOutput, string, error) {
	if rt == nil {
		return nil, "", newCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, "container runtime is required to diff session workspace", nil)
	}
	if _, err := os.Stat(session.RepoPath); err != nil {
		return nil, "", err
	}

	boundary, err := randomSandboxBoundary()
	if err != nil {
		return nil, "", err
	}
	statFlag := "0"
	if statOnly {
		statFlag = "1"
	}
	ctlFlag := "0"
	if includeControl && session.WorkspaceMode == workspaceModeWorkspace {
		ctlFlag = "1"
	}

	cmdArgs := make([]string, 0, 6+len(selectedRepos)*2)
	cmdArgs = append(cmdArgs, "/bin/sh", "-c", sandboxDiffScript, "work-diff", boundary, statFlag, ctlFlag)
	repoByRel := make(map[string]attachedRepo, len(selectedRepos))
	for _, repo := range selectedRepos {
		rel := sandboxRepoRelPath(session, repo)
		base := strings.TrimSpace(repo.BaseCommit)
		if base == "" {
			base = strings.TrimSpace(session.BaseCommit)
		}
		if base == "" {
			base = "HEAD"
		}
		cmdArgs = append(cmdArgs, rel, base)
		repoByRel[rel] = repo
	}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	spec := newAirgappedInspectSpec(rt, image, session.RepoPath, cmdArgs)
	if err := rt.RunEphemeral(ctx, spec, &stdout, &stderr); err != nil {
		return nil, "", classifySandboxEphemeralError("sandbox git diff failed", err, stderr.String(), true)
	}

	result := make(map[string]repoDiffOutput, len(selectedRepos)+1)
	var controlDiff *repoDiffOutput
	sawControl := false
	seenRels := make(map[string]struct{}, len(selectedRepos))
	sections := strings.Split(stdout.String(), boundary+":SECTION:")
	for _, sec := range sections[1:] {
		endIdx := strings.Index(sec, "\n"+boundary+":END")
		if endIdx >= 0 {
			sec = sec[:endIdx]
		}
		header, body, _ := strings.Cut(sec, "\n")
		fields := parseSandboxFields(body, boundary)
		switch {
		case header == "CONTROL":
			sawControl = true
			if errMsg := strings.TrimSpace(fields["err"]); errMsg != "" {
				return nil, "", fmt.Errorf("sandbox control-files diff failed: %s", errMsg)
			}
			if strings.TrimSpace(fields["rc"]) != "0" {
				errMsg := strings.TrimSpace(fields["stderr"])
				if errMsg == "" {
					errMsg = "git diff failed for control-files in sandbox"
				}
				return nil, "", fmt.Errorf("sandbox control-files diff failed: %s", errMsg)
			}
			if strings.TrimSpace(fields["porcelain_rc"]) != "0" {
				errMsg := strings.TrimSpace(fields["porcelain_stderr"])
				if errMsg == "" {
					errMsg = "git status failed for control-files in sandbox"
				}
				return nil, "", fmt.Errorf("sandbox control-files status failed: %s", errMsg)
			}
			_, _, _, changed := parsePorcelainZ(fields["porcelain"])
			filtered := filterOutAttachedRepoPaths(changed, session.AttachedRepos)
			statText := fields["stat"]
			diffText := fields["diff"]
			if len(filtered) > 0 || strings.TrimSpace(statText) != "" || strings.TrimSpace(diffText) != "" {
				controlDiff = &repoDiffOutput{
					Branch:              "control-files",
					Stat:                statText,
					Diff:                diffText,
					ChangedControlFiles: filtered,
				}
			}
		case strings.HasPrefix(header, "REPO:"):
			rel := strings.TrimPrefix(header, "REPO:")
			repo, ok := repoByRel[rel]
			if !ok {
				continue
			}
			seenRels[rel] = struct{}{}
			if errMsg := strings.TrimSpace(fields["err"]); errMsg != "" {
				return nil, "", fmt.Errorf("git diff for %s failed: %s", repo.Name, errMsg)
			}
			if strings.TrimSpace(fields["rc"]) != "0" {
				errMsg := strings.TrimSpace(fields["stderr"])
				if errMsg == "" {
					errMsg = "git diff failed in sandbox"
				}
				return nil, "", fmt.Errorf("git diff for %s failed: %s", repo.Name, errMsg)
			}
			branch := strings.TrimSpace(fields["branch"])
			baseCommit := repo.BaseCommit
			if baseCommit == "" {
				baseCommit = session.BaseCommit
			}
			result[repo.Name] = repoDiffOutput{
				Branch:     branch,
				BaseCommit: baseCommit,
				Stat:       fields["stat"],
				Diff:       fields["diff"],
			}
		}
	}
	if ctlFlag == "1" && !sawControl {
		return nil, "", errors.New("sandbox control-files diff failed: missing inspector output")
	}
	for rel, repo := range repoByRel {
		if _, ok := seenRels[rel]; !ok {
			return nil, "", fmt.Errorf("git diff for %s failed: missing inspector output", repo.Name)
		}
	}
	var controlKey string
	if controlDiff != nil {
		controlKey = controlFilesDiffKey
		if _, exists := result[controlKey]; exists {
			controlKey = controlFilesReservedKey
		}
		result[controlKey] = *controlDiff
	}
	return result, controlKey, nil
}

// sandboxBundleResolveScript resolves the source ref to bundle inside the
// airgapped container without host git ever touching <session>/workspace.
// It prefers the currently checked-out branch first (matching status/diff).
// When HEAD is detached, it falls back to the recorded pinned branch ONLY when
// HEAD still points to that exact commit; otherwise it reports DETACHED with
// the detached commit SHA so callers never silently drop detached commits.
const sandboxBundleResolveScript = `
set -u
REL="$1"
PINNED="$2"
BASE="$3"
if [ "$REL" = "." ]; then
	DIR="/work"
else
	DIR="/work/$REL"
fi
if [ ! -d "$DIR" ]; then
	printf 'MISSING:%s\n' "$REL"
	exit 0
fi
git_ro() {
	git -c safe.directory='*' -c core.hooksPath=/dev/null -c core.fsmonitor=false -c core.sshCommand=false --no-optional-locks "$@"
}
HAS_BASE="0"
if [ -n "$BASE" ] && git_ro -C "$DIR" cat-file -e "${BASE}^{commit}" 2>/dev/null; then
	HAS_BASE="1"
fi
CUR=$(git_ro -C "$DIR" branch --show-current 2>/dev/null || true)
if [ -n "$CUR" ] && git_ro -C "$DIR" show-ref --verify --quiet "refs/heads/$CUR"; then
	TIP=$(git_ro -C "$DIR" rev-parse "refs/heads/$CUR" 2>/dev/null || true)
	printf 'CURRENT:%s\nTIP:%s\nHAS_BASE:%s\n' "$CUR" "$TIP" "$HAS_BASE"
	exit 0
fi
HEAD_SHA=$(git_ro -C "$DIR" rev-parse --verify "HEAD^{commit}" 2>/dev/null || true)
PINNED_SHA=""
if [ -n "$PINNED" ] && git_ro -C "$DIR" show-ref --verify --quiet "refs/heads/$PINNED"; then
	PINNED_SHA=$(git_ro -C "$DIR" rev-parse "refs/heads/$PINNED" 2>/dev/null || true)
fi
if [ -n "$PINNED_SHA" ] && [ -n "$HEAD_SHA" ] && [ "$HEAD_SHA" = "$PINNED_SHA" ]; then
	printf 'PINNED:%s\nTIP:%s\nHAS_BASE:%s\n' "$PINNED" "$PINNED_SHA" "$HAS_BASE"
	exit 0
fi
printf 'DETACHED:%s\nHAS_BASE:%s\n' "$HEAD_SHA" "$HAS_BASE"
`

// fetchPrivateRepoViaBundle streams a delta (or full fallback) Git bundle out
// of an airgapped read-only container into a private host temp file, then
// imports it into the host repository with `fetch.fsckObjects=true` and hooks
// disabled. Host git NEVER runs on <session>/workspace.
func fetchPrivateRepoViaBundle(
	ctx context.Context,
	rt containerRuntime,
	image string,
	session sessionRecord,
	repo attachedRepo,
	targetBranchOverride string,
	force bool,
) (fetchRepoResult, error) {
	if rt == nil {
		return fetchRepoResult{}, newCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, "container runtime is required for sandboxed bundle fetch", nil)
	}
	if strings.TrimSpace(repo.SourcePath) == "" {
		return fetchRepoResult{}, newCLIError(ExitInternal, ErrCodeInternal, fmt.Sprintf("repository %q has no host source path recorded", repo.Name), nil)
	}
	if _, err := os.Stat(repo.SourcePath); err != nil {
		return fetchRepoResult{}, fmt.Errorf("host repository %q missing at %s: %w", repo.Name, repo.SourcePath, err)
	}
	if _, err := os.Stat(session.RepoPath); err != nil {
		return fetchRepoResult{}, fmt.Errorf("session workspace missing at %s: %w", session.RepoPath, err)
	}

	rel := sandboxRepoRelPath(session, repo)
	pinnedBranch := strings.TrimSpace(repo.Branch)
	targetBranch := strings.TrimSpace(targetBranchOverride)
	explicitTarget := targetBranch != ""
	if explicitTarget {
		if err := validateFetchBranchName(ctx, repo.SourcePath, targetBranch); err != nil {
			return fetchRepoResult{}, fmt.Errorf("validate target branch for %s: %w", repo.Name, err)
		}
	}
	baseCommit := strings.TrimSpace(repo.BaseCommit)
	if baseCommit == "" {
		baseCommit = strings.TrimSpace(session.BaseCommit)
	}

	var resolveOut bytes.Buffer
	var resolveErr bytes.Buffer
	resolveSpec := newAirgappedInspectSpec(rt, image, session.RepoPath, []string{
		"/bin/sh", "-c", sandboxBundleResolveScript, "work-fetch-resolve", rel, pinnedBranch, baseCommit,
	})
	if err := rt.RunEphemeral(ctx, resolveSpec, &resolveOut, &resolveErr); err != nil {
		return fetchRepoResult{}, classifySandboxEphemeralError(fmt.Sprintf("inspect source branch for %s in sandbox", repo.Name), err, resolveErr.String(), true)
	}

	var sourceKind string
	var sourceBranch string
	var sourceTip string
	var missingRel string
	var containerHasBase bool
	for _, rawLine := range strings.Split(resolveOut.String(), "\n") {
		line := strings.TrimSpace(rawLine)
		switch {
		case strings.HasPrefix(line, "MISSING:"):
			sourceKind = "MISSING"
			missingRel = strings.TrimSpace(strings.TrimPrefix(line, "MISSING:"))
		case strings.HasPrefix(line, "CURRENT:"):
			sourceKind = "CURRENT"
			sourceBranch = strings.TrimPrefix(line, "CURRENT:")
		case strings.HasPrefix(line, "PINNED:"):
			sourceKind = "PINNED"
			sourceBranch = strings.TrimPrefix(line, "PINNED:")
		case strings.HasPrefix(line, "DETACHED:"):
			sourceKind = "DETACHED"
			sourceTip = strings.TrimSpace(strings.TrimPrefix(line, "DETACHED:"))
		case strings.HasPrefix(line, "TIP:"):
			sourceTip = strings.TrimSpace(strings.TrimPrefix(line, "TIP:"))
		case strings.HasPrefix(line, "HAS_BASE:"):
			containerHasBase = strings.TrimSpace(strings.TrimPrefix(line, "HAS_BASE:")) == "1"
		}
	}

	if sourceKind == "MISSING" {
		return fetchRepoResult{}, newCLIError(
			ExitInternal,
			ErrCodeInternal,
			fmt.Sprintf("repository directory missing in session workspace: %s", missingRel),
			nil,
		)
	}

	var sourceRef string
	switch sourceKind {
	case "DETACHED":
		if explicitTarget && sourceTip != "" {
			sourceBranch = "HEAD"
			sourceRef = "HEAD"
		} else {
			msg := fmt.Sprintf(
				"refusing to fetch %s: HEAD is detached and recorded session branch %q does not exist in private repo; check out a branch inside the session first",
				repo.Name,
				pinnedBranch,
			)
			if sourceTip != "" {
				msg = fmt.Sprintf(
					"refusing to fetch %s: HEAD is detached at %s (differs from recorded session branch %q); re-run with --branch <name> to fetch detached HEAD or check out a branch inside the session first",
					repo.Name,
					shortCommitSHA(sourceTip),
					pinnedBranch,
				)
			}
			return fetchRepoResult{}, newCLIError(ExitPolicyRefused, ErrCodePolicyRefused, msg, nil)
		}
	default:
		if strings.TrimSpace(sourceBranch) == "" {
			return fetchRepoResult{}, newCLIError(
				ExitPolicyRefused,
				ErrCodePolicyRefused,
				fmt.Sprintf(
					"refusing to fetch %s: HEAD is detached and recorded session branch %q does not exist in private repo; check out a branch inside the session first",
					repo.Name,
					pinnedBranch,
				),
				nil,
			)
		}
		if err := validateFetchBranchName(ctx, repo.SourcePath, sourceBranch); err != nil {
			return fetchRepoResult{}, fmt.Errorf("resolve source branch for %s: %w", repo.Name, err)
		}
		sourceRef = "refs/heads/" + sourceBranch
	}

	if targetBranch == "" {
		targetBranch = pinnedBranch
		if targetBranch == "" {
			targetBranch = sourceBranch
		}
	}
	if !explicitTarget {
		if err := validateFetchBranchName(ctx, repo.SourcePath, targetBranch); err != nil {
			return fetchRepoResult{}, fmt.Errorf("validate target branch for %s: %w", repo.Name, err)
		}
	}

	var prevCommit string
	if gitBranchExists(ctx, repo.SourcePath, targetBranch) {
		if sha, resolveSHAErr := gitResolveCommit(ctx, repo.SourcePath, "refs/heads/"+targetBranch); resolveSHAErr == nil {
			prevCommit = sha
		}
	}

	if prevCommit != "" && sourceTip != "" && prevCommit == sourceTip {
		return fetchRepoResult{
			Name:           repo.Name,
			SourcePath:     repo.SourcePath,
			SourceBranch:   sourceBranch,
			TargetBranch:   targetBranch,
			PreviousCommit: prevCommit,
			Commit:         sourceTip,
			Updated:        false,
		}, nil
	}

	hostHasBase := false
	if baseCommit != "" {
		if _, _, catErr := runGitCapture(ctx, repo.SourcePath, "cat-file", "-e", baseCommit+"^{commit}"); catErr == nil {
			hostHasBase = true
		}
	}
	useDelta := hostHasBase && containerHasBase && baseCommit != "" && (sourceTip == "" || sourceTip != baseCommit)

	containerDir := containerSandboxWorkDir
	if rel != "." {
		containerDir = path.Join(containerSandboxWorkDir, rel)
	}

	createBundle := func(delta bool) (string, string, error) {
		bundleFile, err := os.CreateTemp("", "work-fetch-*.bundle")
		if err != nil {
			return "", "", fmt.Errorf("create temp bundle file: %w", err)
		}
		bundlePath := bundleFile.Name()
		if err := bundleFile.Chmod(0o600); err != nil {
			_ = bundleFile.Close()
			_ = os.Remove(bundlePath)
			return "", "", err
		}

		cmd := []string{
			"git",
			"-c", "safe.directory=*",
			"-c", "core.hooksPath=/dev/null",
			"-c", "core.fsmonitor=false",
			"-c", "core.sshCommand=false",
			"--no-optional-locks",
			"-C", containerDir,
			"bundle", "create", "-", sourceRef,
		}
		if delta {
			cmd = append(cmd, "^"+baseCommit)
		}
		var bundleErr bytes.Buffer
		bundleSpec := newAirgappedInspectSpec(rt, image, session.RepoPath, cmd)
		runErr := rt.RunEphemeral(ctx, bundleSpec, bundleFile, &bundleErr)
		closeErr := bundleFile.Close()
		errText := strings.TrimSpace(bundleErr.String())
		if runErr != nil {
			_ = os.Remove(bundlePath)
			return "", errText, runErr
		}
		if closeErr != nil {
			_ = os.Remove(bundlePath)
			return "", errText, closeErr
		}
		return bundlePath, errText, nil
	}

	bundlePath, errText, runErr := createBundle(useDelta)
	if runErr != nil && useDelta && strings.Contains(strings.ToLower(errText), "empty bundle") {
		if prevCommit != "" && sourceTip != "" && prevCommit == sourceTip {
			return fetchRepoResult{
				Name:           repo.Name,
				SourcePath:     repo.SourcePath,
				SourceBranch:   sourceBranch,
				TargetBranch:   targetBranch,
				PreviousCommit: prevCommit,
				Commit:         sourceTip,
				Updated:        false,
			}, nil
		}
		bundlePath, errText, runErr = createBundle(false)
	}
	if runErr != nil {
		return fetchRepoResult{}, classifySandboxEphemeralError(fmt.Sprintf("create git bundle for %s (%s)", repo.Name, sourceBranch), runErr, errText, false)
	}
	defer func() { _ = os.Remove(bundlePath) }()

	refspec := sourceRef + ":refs/heads/" + targetBranch
	if force {
		refspec = "+" + refspec
	}
	args := []string{
		"-c", "fetch.fsckObjects=true",
		"fetch", "--no-tags", "--no-recurse-submodules",
		bundlePath,
		refspec,
	}
	if _, stderr, err := runGitCapture(ctx, repo.SourcePath, args...); err != nil {
		lowerStderr := strings.ToLower(stderr)
		if !force && strings.Contains(lowerStderr, "non-fast-forward") {
			return fetchRepoResult{}, newCLIError(
				ExitConflict,
				ErrCodeConflict,
				fmt.Sprintf(
					"fetch %s (%s) rejected (non-fast-forward): host branch %q has diverged; re-run with --force to overwrite or --branch to fetch into another branch: %s",
					repo.Name,
					refspec,
					targetBranch,
					stderr,
				),
				err,
			)
		}
		if strings.Contains(lowerStderr, "refusing to fetch into branch") ||
			strings.Contains(lowerStderr, "checked out at") ||
			strings.Contains(lowerStderr, "cannot lock ref") ||
			strings.Contains(lowerStderr, "reference already exists") ||
			strings.Contains(lowerStderr, "[rejected]") {
			msg := fmt.Sprintf("fetch %s (%s) conflict: %v", repo.Name, refspec, err)
			if stderr != "" {
				msg = fmt.Sprintf("fetch %s (%s) conflict: %s", repo.Name, refspec, stderr)
			}
			return fetchRepoResult{}, newCLIError(ExitConflict, ErrCodeConflict, msg, err)
		}
		msg := fmt.Sprintf("fetch %s (%s): %v", repo.Name, refspec, err)
		if stderr != "" {
			msg = fmt.Sprintf("fetch %s (%s): %v: %s", repo.Name, refspec, err, stderr)
		}
		return fetchRepoResult{}, newCLIError(ExitInternal, ErrCodeInternal, msg, err)
	}

	newCommit, err := gitResolveCommit(ctx, repo.SourcePath, "refs/heads/"+targetBranch)
	if err != nil {
		return fetchRepoResult{}, newCLIError(ExitInternal, ErrCodeInternal, fmt.Sprintf("resolve fetched branch %s in %s: %v", targetBranch, repo.SourcePath, err), err)
	}

	return fetchRepoResult{
		Name:           repo.Name,
		SourcePath:     repo.SourcePath,
		SourceBranch:   sourceBranch,
		TargetBranch:   targetBranch,
		PreviousCommit: prevCommit,
		Commit:         newCommit,
		Updated:        prevCommit != newCommit,
	}, nil
}
