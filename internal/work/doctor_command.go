package work

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/spf13/cobra"
)

const (
	doctorStatusOK   = "ok"
	doctorStatusWarn = "warn"
	doctorStatusFail = "fail"
)

type doctorReport struct {
	Status   string        `json:"status"`
	Checks   []doctorCheck `json:"checks"`
	Failures int           `json:"failures"`
	Warnings int           `json:"warnings"`
}

type doctorCheck struct {
	Status  string `json:"status"`
	Area    string `json:"area"`
	ID      string `json:"id"`
	Target  string `json:"target,omitempty"`
	Message string `json:"message"`
}

func (a *App) newDoctorCommand() *cobra.Command {
	jsonOutput := false
	strict := false
	runtimeFlag := ""
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check work configuration and local prerequisites",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if runtimeFlag != "" {
				if err := validateRuntimeName(runtimeFlag, false); err != nil {
					return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
				}
			}
			report := a.runDoctor(cmd.Context(), runtimeFlag)
			if jsonOutput {
				if err := json.NewEncoder(a.out).Encode(report); err != nil {
					return err
				}
			} else {
				a.printDoctorReport(report)
			}
			if report.Failures > 0 || (strict && report.Warnings > 0) {
				err := ExitError{Code: 1, Err: doctorExitError(report, strict)}
				if jsonOutput {
					return ReportedError{Err: err}
				}
				return err
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	cmd.Flags().BoolVar(&strict, "strict", false, "exit non-zero when warnings are present")
	cmd.Flags().StringVar(&runtimeFlag, "runtime", "", "container runtime to check: auto, docker, or apple")
	return cmd
}

func (a *App) runDoctor(ctx context.Context, runtimeOverride string) doctorReport {
	report := doctorReport{Status: doctorStatusOK}
	report.checkPlatform()
	report.checkTool("runtime", "runtime.git", "git")

	requestedRuntime := strings.TrimSpace(runtimeOverride)
	var loadedCfg *Config

	configPath, err := resolveConfigPath(a.configPath)
	if err != nil {
		report.add(doctorStatusFail, "config", "config.path", "", fmt.Sprintf("resolve config path: %s", err))
		a.checkRuntimes(ctx, &report, requestedRuntime)
		report.finish()
		return report
	}
	report.add(doctorStatusOK, "config", "config.path", configPath, "config path resolved")
	if report.checkPrivatePath("config", "config.dir", filepath.Dir(configPath), "config directory", true, 0o700, "config directory does not exist; run `work init`") &&
		report.checkPrivatePath("config", "config.file", configPath, "config file", false, 0o600, "config file does not exist; run `work init`") {
		cfg, loadErr := LoadConfig(configPath)
		if loadErr != nil {
			report.add(doctorStatusFail, "config", "config.load", configPath, fmt.Sprintf("load config: %s", loadErr))
		} else if !cfg.Exists {
			report.add(doctorStatusFail, "config", "config.exists", configPath, "config file does not exist; run `work init`")
		} else {
			loadedCfg = cfg
			if requestedRuntime == "" {
				requestedRuntime = cfg.Container.EffectiveRuntime()
			}
			report.add(doctorStatusOK, "config", "config.load", configPath, "config parses and validates")
			report.add(doctorStatusOK, "config", "config.runtime", cfg.Container.EffectiveRuntime(), "container runtime is configured")
			report.add(doctorStatusOK, "config", "config.base_image", cfg.Container.BaseImage, "container base image is configured")
			report.add(doctorStatusOK, "config", "config.shell", cfg.Container.Shell, "container shell is configured")
			report.add(doctorStatusOK, "config", "config.canonical_root", cfg.Container.EffectiveCanonicalRoot(), "canonical container mount root is configured")
			report.add(doctorStatusOK, "config", "config.home", cfg.Container.EffectiveHome(), "container home path is configured")
		}
	}

	a.checkRuntimes(ctx, &report, requestedRuntime)

	if loadedCfg != nil {
		stateRoot, rootErr := loadedCfg.StateRootPath()
		if rootErr != nil {
			report.add(doctorStatusFail, "state", "state.root", loadedCfg.State.Root, rootErr.Error())
		} else if report.checkPrivatePath("state", "state.root", stateRoot, "state root", true, 0o700, "state root does not exist; run `work init`") {
			report.checkPrivatePath("state", "state.sessions", filepath.Join(stateRoot, "sessions"), "sessions directory", true, 0o700, "sessions directory does not exist; run `work init`")
			report.checkPrivatePath("state", "state.archive", filepath.Join(stateRoot, "archive"), "archive directory", true, 0o700, "archive directory does not exist; run `work init`")
			report.checkPrivatePath("state", "state.locks", filepath.Join(stateRoot, "locks"), "locks directory", true, 0o700, "locks directory does not exist; run `work init`")
			report.checkPrivatePath("state", "state.cache", filepath.Join(stateRoot, "cache"), "cache directory", true, 0o700, "cache directory does not exist; run `work init`")
			if supportsCoW(stateRoot) {
				report.add(doctorStatusOK, "state", "state.cow", stateRoot, "filesystem supports copy-on-write cloning")
			} else {
				report.add(doctorStatusWarn, "state", "state.cow", stateRoot, "filesystem does not support copy-on-write cloning (using byte copy fallback)")
			}
			report.checkStaleStageDirs(stateRoot)
		}
	}

	report.finish()
	return report
}

func (a *App) checkRuntimes(ctx context.Context, report *doctorReport, requested string) {
	mode := strings.TrimSpace(requested)
	if mode == "" {
		mode = runtimeAuto
	}
	makeRuntime := a.runtimeFactory
	if makeRuntime == nil {
		makeRuntime = defaultRuntimeFactory
	}

	checkSingle := func(name, bin, label string) {
		rt, err := makeRuntime(name)
		if err != nil {
			report.add(doctorStatusFail, "runtime", "runtime."+name, bin, err.Error())
			return
		}
		if err := rt.Available(ctx); err != nil {
			report.add(doctorStatusFail, "runtime", "runtime."+name, bin, err.Error())
			return
		}
		report.add(doctorStatusOK, "runtime", "runtime."+name, bin, label+" runtime is available")
	}

	switch mode {
	case runtimeDocker:
		checkSingle(runtimeDocker, "docker", "Docker")
	case runtimeApple:
		if runtime.GOOS != "darwin" && a.runtimeFactory == nil {
			report.add(doctorStatusFail, "runtime", "runtime.apple", "container", "Apple container runtime is only supported on macOS")
			return
		}
		checkSingle(runtimeApple, "container", "Apple container")
	default:
		candidates := autoRuntimeOrder(runtime.GOOS)
		healthyCount := 0
		for _, name := range candidates {
			rt, err := makeRuntime(name)
			if err != nil {
				continue
			}
			checkID := "runtime." + name
			if availErr := rt.Available(ctx); availErr == nil {
				healthyCount++
				report.add(doctorStatusOK, "runtime", checkID, rt.Binary(), fmt.Sprintf("%s runtime is available", name))
			} else {
				report.add(doctorStatusWarn, "runtime", checkID, rt.Binary(), availErr.Error())
			}
		}
		if healthyCount == 0 {
			report.add(doctorStatusFail, "runtime", "runtime.auto", "auto", "no healthy container runtime available (checked Docker and Apple container)")
		}
	}
}

func doctorExitError(report doctorReport, strict bool) error {
	if report.Failures > 0 {
		return fmt.Errorf("doctor found %d failure(s) and %d warning(s)", report.Failures, report.Warnings)
	}
	if strict && report.Warnings > 0 {
		return fmt.Errorf("doctor found %d warning(s)", report.Warnings)
	}
	return errors.New("doctor found issues")
}

func (a *App) printDoctorReport(report doctorReport) {
	for _, check := range report.Checks {
		target := ""
		if check.Target != "" {
			target = " " + check.Target
		}
		_, _ = fmt.Fprintf(a.out, "%-4s %-22s %s%s\n", check.Status, check.ID, check.Message, target)
	}
	_, _ = fmt.Fprintf(a.out, "status: %s (%d failure(s), %d warning(s))\n", report.Status, report.Failures, report.Warnings)
}

func (r *doctorReport) checkPlatform() {
	if !isSupportedOS(runtime.GOOS) {
		r.add(doctorStatusFail, "runtime", "runtime.os", runtime.GOOS, "work supports macOS and Linux")
	} else {
		r.add(doctorStatusOK, "runtime", "runtime.os", runtime.GOOS, "operating system is supported")
	}
	if !isSupportedArch(runtime.GOARCH) {
		r.add(doctorStatusFail, "runtime", "runtime.arch", runtime.GOARCH, "work supports amd64 and arm64")
	} else {
		r.add(doctorStatusOK, "runtime", "runtime.arch", runtime.GOARCH, "architecture is supported")
	}
}

func (r *doctorReport) checkTool(area, id, tool string) {
	p, err := exec.LookPath(tool)
	if err != nil {
		r.add(doctorStatusFail, area, id, tool, fmt.Sprintf("%s not found on PATH", tool))
		return
	}
	r.add(doctorStatusOK, area, id, p, "required tool is available")
}

func (r *doctorReport) checkPrivatePath(area, id, p, label string, wantDir bool, mode os.FileMode, missingMessage string) bool {
	info, err := os.Lstat(filepath.Clean(p))
	if errors.Is(err, os.ErrNotExist) {
		r.add(doctorStatusFail, area, id, p, missingMessage)
		return false
	}
	if err != nil {
		r.add(doctorStatusFail, area, id, p, fmt.Sprintf("stat %s: %s", label, err))
		return false
	}
	if err := ensurePrivateInfo(p, label, info, wantDir, mode); err != nil {
		r.add(doctorStatusFail, area, id, p, err.Error())
		return false
	}
	r.add(doctorStatusOK, area, id, p, fmt.Sprintf("%s is private", label))
	return true
}

func (r *doctorReport) checkStaleStageDirs(stateRoot string) {
	stale, err := (&sessionStore{root: stateRoot}).ListStaleStages()
	if err != nil {
		r.add(doctorStatusFail, "state", "state.staging", stateRoot, fmt.Sprintf("read state root for leftover staging directories: %s", err))
		return
	}
	sessionsDir := filepath.Join(stateRoot, "sessions")
	if sessionsRoot, openErr := openRealDirRoot(sessionsDir, "sessions directory"); openErr == nil {
		defer func() { _ = sessionsRoot.Close() }()
		if sessionEntries, sessErr := readDirInRoot(sessionsRoot); sessErr == nil {
			for _, sessEntry := range sessionEntries {
				sessName := sessEntry.Name()
				sessRoot, subOpenErr := openRealSubdirRoot(sessionsRoot, sessName, "session directory")
				if subOpenErr != nil {
					continue
				}
				subEntries, subErr := readDirInRoot(sessRoot)
				if subErr == nil {
					for _, sub := range subEntries {
						subName := sub.Name()
						if !strings.HasPrefix(subName, stageDirPrefix) {
							continue
						}
						info, lstatErr := sessRoot.Lstat(subName)
						if lstatErr != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
							continue
						}
						stale = append(stale, filepath.ToSlash(filepath.Join("sessions", sessName, subName)))
					}
				}
				_ = sessRoot.Close()
			}
		}
	}
	if len(stale) == 0 {
		r.add(doctorStatusOK, "state", "state.staging", stateRoot, "no leftover staging directories")
		return
	}
	noun := "directory"
	if len(stale) != 1 {
		noun = "directories"
	}
	r.add(
		doctorStatusWarn,
		"state",
		"state.staging",
		stateRoot,
		fmt.Sprintf("found %d leftover staging %s (%s); remove if no work command is running", len(stale), noun, strings.Join(stale, ", ")),
	)
}

func (r *doctorReport) finish() {
	r.Failures = 0
	r.Warnings = 0
	for _, check := range r.Checks {
		switch check.Status {
		case doctorStatusFail:
			r.Failures++
		case doctorStatusWarn:
			r.Warnings++
		}
	}
	switch {
	case r.Failures > 0:
		r.Status = doctorStatusFail
	case r.Warnings > 0:
		r.Status = doctorStatusWarn
	default:
		r.Status = doctorStatusOK
	}
}

func (r *doctorReport) add(status, area, id, target, message string) {
	r.Checks = append(r.Checks, doctorCheck{Status: status, Area: area, ID: id, Target: target, Message: message})
}
