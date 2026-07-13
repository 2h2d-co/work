package work

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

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
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check work configuration and local prerequisites",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			report := a.runDoctor()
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
	return cmd
}

func (a *App) runDoctor() doctorReport {
	report := doctorReport{Status: doctorStatusOK}
	report.checkPlatform()
	report.checkTool("runtime", "runtime.container", "container")
	report.checkTool("runtime", "runtime.git", "git")

	configPath, err := resolveConfigPath(a.configPath)
	if err != nil {
		report.add(doctorStatusFail, "config", "config.path", "", fmt.Sprintf("resolve config path: %s", err))
		report.finish()
		return report
	}
	report.add(doctorStatusOK, "config", "config.path", configPath, "config path resolved")
	if !report.checkPrivatePath("config", "config.dir", filepath.Dir(configPath), "config directory", true, 0o700, "config directory does not exist; run `work init`") {
		report.finish()
		return report
	}
	if !report.checkPrivatePath("config", "config.file", configPath, "config file", false, 0o600, "config file does not exist; run `work init`") {
		report.finish()
		return report
	}
	cfg, err := LoadConfig(configPath)
	if err != nil {
		report.add(doctorStatusFail, "config", "config.load", configPath, fmt.Sprintf("load config: %s", err))
		report.finish()
		return report
	}
	if !cfg.Exists {
		report.add(doctorStatusFail, "config", "config.exists", configPath, "config file does not exist; run `work init`")
		report.finish()
		return report
	}
	report.add(doctorStatusOK, "config", "config.load", configPath, "config parses and validates")
	report.add(doctorStatusOK, "config", "config.base_image", cfg.Container.BaseImage, "container base image is configured")
	report.add(doctorStatusOK, "config", "config.shell", cfg.Container.Shell, "container shell is configured")

	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		report.add(doctorStatusFail, "state", "state.root", cfg.State.Root, err.Error())
	} else if report.checkPrivatePath("state", "state.root", stateRoot, "state root", true, 0o700, "state root does not exist; run `work init`") {
		dbPath := stateDBPath(stateRoot)
		if report.checkPrivatePath("state", "state.db", dbPath, "state database", false, 0o600, "state database does not exist; run `work init`") {
			store, version, err := openStateStoreReadOnly(stateRoot)
			if err != nil {
				report.add(doctorStatusFail, "state", "state.db.version", dbPath, err.Error())
			} else {
				report.add(doctorStatusOK, "state", "state.db.version", dbPath, fmt.Sprintf("state database schema version %d", version))
				if err := store.close(); err != nil {
					report.add(doctorStatusFail, "state", "state.db.close", dbPath, err.Error())
				}
			}
		}
	}
	report.finish()
	return report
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
	if runtime.GOOS != "darwin" {
		r.add(doctorStatusFail, "runtime", "runtime.os", runtime.GOOS, "work currently supports macOS only")
	} else {
		r.add(doctorStatusOK, "runtime", "runtime.os", runtime.GOOS, "operating system is macOS")
	}
	if runtime.GOARCH != "arm64" {
		r.add(doctorStatusFail, "runtime", "runtime.arch", runtime.GOARCH, "work currently supports Apple Silicon only")
	} else {
		r.add(doctorStatusOK, "runtime", "runtime.arch", runtime.GOARCH, "architecture is Apple Silicon")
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
