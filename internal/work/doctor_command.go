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
	host := ""
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check work configuration and local prerequisites",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if isRemoteHost(host) {
				sshTarget, forwardAgent, hostRuntime := a.loadOptionalConfig().ResolveHostAlias(host)
				effectiveRuntime := runtimeFlag
				if effectiveRuntime == "" {
					effectiveRuntime = hostRuntime
				}
				remoteArgs := []string{"doctor"}
				if effectiveRuntime != "" {
					remoteArgs = append(remoteArgs, "--runtime", effectiveRuntime)
				}
				if jsonOutput {
					remoteArgs = append(remoteArgs, "--json")
				}
				if strict {
					remoteArgs = append(remoteArgs, "--strict")
				}
				return a.dispatchRemoteWithOptions(cmd.Context(), sshTarget, false, forwardAgent, remoteArgs)
			}
			if runtimeFlag != "" {
				if err := validateRuntimeName(runtimeFlag, false); err != nil {
					return err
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
			if report.Failures > 0 || strict && report.Warnings > 0 {
				return ExitError{Code: 1, Err: doctorExitError(report, strict)}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	cmd.Flags().BoolVar(&strict, "strict", false, "exit non-zero when warnings are present")
	cmd.Flags().StringVar(&runtimeFlag, "runtime", "", "container runtime to check: auto, docker, or apple")
	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host")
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
			dbPath := stateDBPath(stateRoot)
			if report.checkPrivatePath("state", "state.db", dbPath, "state database", false, 0o600, "state database does not exist; run `work init`") {
				store, version, openErr := openStateStoreReadOnly(stateRoot)
				if openErr != nil {
					report.add(doctorStatusFail, "state", "state.db.version", dbPath, openErr.Error())
				} else {
					if version < stateDBVersion {
						report.add(doctorStatusWarn, "state", "state.db.version", dbPath, fmt.Sprintf("state database schema version %d (will migrate to %d on next write)", version, stateDBVersion))
					} else {
						report.add(doctorStatusOK, "state", "state.db.version", dbPath, fmt.Sprintf("state database schema version %d", version))
					}
					if closeErr := store.close(); closeErr != nil {
						report.add(doctorStatusFail, "state", "state.db.close", dbPath, closeErr.Error())
					}
				}
			}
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

	switch mode {
	case runtimeDocker:
		rt, err := makeRuntime(runtimeDocker)
		if err != nil {
			report.add(doctorStatusFail, "runtime", "runtime.docker", "docker", err.Error())
			return
		}
		if err := rt.Available(ctx); err != nil {
			report.add(doctorStatusFail, "runtime", "runtime.docker", "docker", err.Error())
			return
		}
		report.add(doctorStatusOK, "runtime", "runtime.docker", "docker", "Docker runtime is available")
	case runtimeApple:
		if runtime.GOOS != "darwin" && a.runtimeFactory == nil {
			report.add(doctorStatusFail, "runtime", "runtime.apple", "container", "Apple container runtime is only supported on macOS")
			return
		}
		rt, err := makeRuntime(runtimeApple)
		if err != nil {
			report.add(doctorStatusFail, "runtime", "runtime.apple", "container", err.Error())
			return
		}
		if err := rt.Available(ctx); err != nil {
			report.add(doctorStatusFail, "runtime", "runtime.apple", "container", err.Error())
			return
		}
		report.add(doctorStatusOK, "runtime", "runtime.apple", "container", "Apple container runtime is available")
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
	path, err := exec.LookPath(tool)
	if err != nil {
		r.add(doctorStatusFail, area, id, tool, fmt.Sprintf("%s not found on PATH", tool))
		return
	}
	r.add(doctorStatusOK, area, id, path, "required tool is available")
}

func (r *doctorReport) checkPrivatePath(area, id, path, label string, wantDir bool, mode os.FileMode, missingMessage string) bool {
	info, err := os.Lstat(filepath.Clean(path))
	if errors.Is(err, os.ErrNotExist) {
		r.add(doctorStatusFail, area, id, path, missingMessage)
		return false
	}
	if err != nil {
		r.add(doctorStatusFail, area, id, path, fmt.Sprintf("stat %s: %s", label, err))
		return false
	}
	if err := ensurePrivateInfo(path, label, info, wantDir, mode); err != nil {
		r.add(doctorStatusFail, area, id, path, err.Error())
		return false
	}
	r.add(doctorStatusOK, area, id, path, fmt.Sprintf("%s is private", label))
	return true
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
