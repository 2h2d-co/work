package work

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
)

const (
	runtimeAuto   = "auto"
	runtimeDocker = "docker"
	runtimeApple  = "apple"

	dockerHostSSHAuthSock = "/run/host-services/ssh-auth.sock"
)

type containerState string

const (
	containerStateRunning containerState = "running"
	containerStateStopped containerState = "stopped"
	containerStateMissing containerState = "missing"
)

type mountSpec struct {
	Source   string
	Target   string
	ReadOnly bool
}

type containerStartSpec struct {
	Name         string
	Image        string
	Workdir      string
	Home         string
	ReadOnlyRoot bool
	SSH          bool
	CPUs         int
	Memory       string
	Mounts       []mountSpec
	Tmpfs        []string
	Env          []string
	Command      []string
}

type containerExecSpec struct {
	ContainerName string
	Workdir       string
	Env           []string
	Command       []string
	Interactive   bool
	TTY           bool
}

type containerRuntime interface {
	Name() string
	Binary() string
	Available(ctx context.Context) error
	ImageExists(ctx context.Context, image string) (bool, error)
	BuildImage(ctx context.Context, tag string, containerfile string, contextDir string, out io.Writer, errOut io.Writer) error
	StartContainer(ctx context.Context, spec containerStartSpec) error
	EnsureStarted(ctx context.Context, name string) error
	InspectState(ctx context.Context, name string) (containerState, error)
	Exec(ctx context.Context, spec containerExecSpec, stdin io.Reader, stdout io.Writer, stderr io.Writer) error
	Remove(ctx context.Context, name string) error
}

func isSupportedOS(goos string) bool {
	return goos == "darwin" || goos == "linux"
}

func isSupportedArch(goarch string) bool {
	return goarch == "arm64" || goarch == "amd64"
}

func requireSupportedPlatform() error {
	if !isSupportedOS(runtime.GOOS) {
		return fmt.Errorf("work supports macOS and Linux (current OS: %s)", runtime.GOOS)
	}
	if !isSupportedArch(runtime.GOARCH) {
		return fmt.Errorf("work supports amd64 and arm64 (current arch: %s)", runtime.GOARCH)
	}
	return nil
}

func (a *App) resolveRuntime(ctx context.Context, requested string) (containerRuntime, error) {
	mode := strings.TrimSpace(requested)
	if mode == "" {
		mode = runtimeAuto
	}
	if err := validateRuntimeName(mode, false); err != nil {
		return nil, err
	}

	makeRuntime := a.runtimeFactory
	if makeRuntime == nil {
		makeRuntime = defaultRuntimeFactory
	}

	if mode != runtimeAuto {
		if mode == runtimeApple && runtime.GOOS != "darwin" && a.runtimeFactory == nil {
			return nil, errors.New("apple container runtime is only supported on macOS")
		}
		return makeRuntime(mode)
	}

	candidates := autoRuntimeOrder(runtime.GOOS)
	var firstInstalled containerRuntime
	for _, name := range candidates {
		rt, err := makeRuntime(name)
		if err != nil {
			continue
		}
		if err := rt.Available(ctx); err == nil {
			return rt, nil
		}
		if firstInstalled == nil {
			if _, lookErr := exec.LookPath(rt.Binary()); lookErr == nil {
				firstInstalled = rt
			}
		}
	}
	if firstInstalled != nil {
		return firstInstalled, nil
	}
	if runtime.GOOS == "darwin" {
		return nil, errors.New("no container runtime available; start Docker or Apple `container`, or pass --runtime docker|apple")
	}
	return nil, errors.New("docker not found on PATH; install and start Docker")
}

func autoRuntimeOrder(goos string) []string {
	if goos == "darwin" {
		return []string{runtimeDocker, runtimeApple}
	}
	return []string{runtimeDocker}
}

func defaultRuntimeFactory(name string) (containerRuntime, error) {
	switch name {
	case runtimeDocker:
		return &dockerRuntime{goos: runtime.GOOS, sshAuthSock: os.Getenv("SSH_AUTH_SOCK")}, nil
	case runtimeApple:
		return &appleRuntime{}, nil
	default:
		return nil, fmt.Errorf("unsupported container runtime %q", name)
	}
}

// dockerRuntime implements containerRuntime using the docker CLI.
type dockerRuntime struct {
	goos        string
	sshAuthSock string
}

func (d *dockerRuntime) Name() string   { return runtimeDocker }
func (d *dockerRuntime) Binary() string { return "docker" }

func (d *dockerRuntime) Available(ctx context.Context) error {
	if _, err := exec.LookPath("docker"); err != nil {
		return fmt.Errorf("docker not found on PATH: %w", err)
	}
	_, stderr, err := runProcessCapture(ctx, "docker", "", "info", "--format", "{{.ServerVersion}}")
	if err != nil {
		if stderr != "" {
			return fmt.Errorf("docker daemon unavailable: %s", stderr)
		}
		return fmt.Errorf("docker daemon unavailable: %w", err)
	}
	return nil
}

func (d *dockerRuntime) ImageExists(ctx context.Context, image string) (bool, error) {
	_, stderr, err := runProcessCapture(ctx, "docker", "", "image", "inspect", image)
	if err == nil {
		return true, nil
	}
	lower := strings.ToLower(stderr)
	if strings.Contains(lower, "no such") || strings.Contains(lower, "not found") {
		return false, nil
	}
	return false, fmt.Errorf("inspect docker image %s: %w: %s", image, err, stderr)
}

func (d *dockerRuntime) BuildImage(ctx context.Context, tag string, containerfile string, contextDir string, out io.Writer, errOut io.Writer) error {
	args := []string{"build", "-t", tag, "-f", containerfile, contextDir}
	return runProcess(ctx, "docker", args, processOptions{Stdout: out, Stderr: errOut})
}

func (d *dockerRuntime) StartContainer(ctx context.Context, spec containerStartSpec) error {
	args := dockerRunArgs(spec, d.goos, d.sshAuthSock)
	_, stderr, err := runProcessCapture(ctx, "docker", "", args...)
	if err != nil {
		if stderr != "" {
			return fmt.Errorf("docker run %s failed: %w: %s", spec.Name, err, stderr)
		}
		return fmt.Errorf("docker run %s failed: %w", spec.Name, err)
	}
	return nil
}

func (d *dockerRuntime) EnsureStarted(ctx context.Context, name string) error {
	_, stderr, err := runProcessCapture(ctx, "docker", "", "start", name)
	if err != nil {
		if stderr != "" {
			return fmt.Errorf("docker start %s failed: %w: %s", name, err, stderr)
		}
		return fmt.Errorf("docker start %s failed: %w", name, err)
	}
	return nil
}

func (d *dockerRuntime) InspectState(ctx context.Context, name string) (containerState, error) {
	stdout, stderr, err := runProcessCapture(ctx, "docker", "", "inspect", "--format", "{{.State.Status}}", name)
	if err != nil {
		lower := strings.ToLower(stderr)
		if strings.Contains(lower, "no such") || strings.Contains(lower, "not found") {
			return containerStateMissing, nil
		}
		return containerStateMissing, fmt.Errorf("docker inspect %s failed: %w: %s", name, err, stderr)
	}
	if strings.EqualFold(strings.TrimSpace(stdout), "running") {
		return containerStateRunning, nil
	}
	return containerStateStopped, nil
}

func (d *dockerRuntime) Exec(ctx context.Context, spec containerExecSpec, stdin io.Reader, stdout io.Writer, stderr io.Writer) error {
	args := dockerExecArgs(spec)
	return runProcess(ctx, "docker", args, processOptions{
		Stdin:  stdin,
		Stdout: stdout,
		Stderr: stderr,
	})
}

func (d *dockerRuntime) Remove(ctx context.Context, name string) error {
	_, stderr, err := runProcessCapture(ctx, "docker", "", "rm", "-f", name)
	if err != nil {
		lower := strings.ToLower(stderr)
		if strings.Contains(lower, "no such") || strings.Contains(lower, "not found") {
			return nil
		}
		if stderr != "" {
			return fmt.Errorf("docker rm -f %s failed: %w: %s", name, err, stderr)
		}
		return fmt.Errorf("docker rm -f %s failed: %w", name, err)
	}
	return nil
}

func dockerRunArgs(spec containerStartSpec, goos string, sshAuthSock string) []string {
	args := []string{"run", "-d", "--init", "--name", spec.Name}
	if spec.ReadOnlyRoot {
		args = append(args, "--read-only")
	}
	for _, tmpfs := range spec.Tmpfs {
		args = append(args, "--tmpfs", tmpfs)
	}
	if spec.CPUs > 0 {
		args = append(args, "--cpus", strconv.Itoa(spec.CPUs))
	}
	if strings.TrimSpace(spec.Memory) != "" {
		args = append(args, "--memory", strings.TrimSpace(spec.Memory))
	}
	if spec.Workdir != "" {
		args = append(args, "-w", spec.Workdir)
	}
	for _, mount := range spec.Mounts {
		args = append(args, "-v", formatBindMount(mount))
	}
	if spec.SSH {
		switch goos {
		case "darwin":
			args = append(args,
				"-v", dockerHostSSHAuthSock+":"+dockerHostSSHAuthSock,
				"-e", "SSH_AUTH_SOCK="+dockerHostSSHAuthSock,
			)
		default:
			if strings.TrimSpace(sshAuthSock) != "" {
				args = append(args,
					"-v", sshAuthSock+":"+dockerHostSSHAuthSock,
					"-e", "SSH_AUTH_SOCK="+dockerHostSSHAuthSock,
				)
			}
		}
	}
	for _, env := range spec.Env {
		args = append(args, "-e", env)
	}
	args = append(args, spec.Image)
	if len(spec.Command) > 0 {
		args = append(args, spec.Command...)
	} else {
		args = append(args, "sleep", "infinity")
	}
	return args
}

func dockerExecArgs(spec containerExecSpec) []string {
	args := []string{"exec"}
	if spec.Interactive {
		args = append(args, "-i")
	}
	if spec.TTY {
		args = append(args, "-t")
	}
	if spec.Workdir != "" {
		args = append(args, "-w", spec.Workdir)
	}
	for _, env := range spec.Env {
		args = append(args, "-e", env)
	}
	args = append(args, spec.ContainerName)
	args = append(args, spec.Command...)
	return args
}

// appleRuntime implements containerRuntime using Apple's `container` CLI.
type appleRuntime struct{}

func (a *appleRuntime) Name() string   { return runtimeApple }
func (a *appleRuntime) Binary() string { return "container" }

func (a *appleRuntime) Available(ctx context.Context) error {
	if _, err := exec.LookPath("container"); err != nil {
		return fmt.Errorf("container CLI not found on PATH: %w", err)
	}
	_, stderr, err := runProcessCapture(ctx, "container", "", "system", "status")
	if err != nil {
		if stderr != "" {
			return fmt.Errorf("apple container system unavailable: %s", stderr)
		}
		return fmt.Errorf("apple container system unavailable: %w", err)
	}
	return nil
}

func (a *appleRuntime) ImageExists(ctx context.Context, image string) (bool, error) {
	_, stderr, err := runProcessCapture(ctx, "container", "", "image", "inspect", image)
	if err == nil {
		return true, nil
	}
	lower := strings.ToLower(stderr)
	if strings.Contains(lower, "not found") || strings.Contains(lower, "no such") {
		return false, nil
	}
	return false, fmt.Errorf("inspect Apple container image %s: %w: %s", image, err, stderr)
}

func (a *appleRuntime) BuildImage(ctx context.Context, tag string, containerfile string, contextDir string, out io.Writer, errOut io.Writer) error {
	args := []string{"build", "-t", tag, "-f", containerfile, contextDir}
	return runProcess(ctx, "container", args, processOptions{Stdout: out, Stderr: errOut})
}

func (a *appleRuntime) StartContainer(ctx context.Context, spec containerStartSpec) error {
	args := appleRunArgs(spec)
	_, stderr, err := runProcessCapture(ctx, "container", "", args...)
	if err != nil {
		if stderr != "" {
			return fmt.Errorf("container run %s failed: %w: %s", spec.Name, err, stderr)
		}
		return fmt.Errorf("container run %s failed: %w", spec.Name, err)
	}
	return nil
}

func (a *appleRuntime) EnsureStarted(ctx context.Context, name string) error {
	_, stderr, err := runProcessCapture(ctx, "container", "", "start", name)
	if err != nil {
		if stderr != "" {
			return fmt.Errorf("container start %s failed: %w: %s", name, err, stderr)
		}
		return fmt.Errorf("container start %s failed: %w", name, err)
	}
	return nil
}

func (a *appleRuntime) InspectState(ctx context.Context, name string) (containerState, error) {
	stdout, stderr, err := runProcessCapture(ctx, "container", "", "inspect", name)
	if err != nil {
		lower := strings.ToLower(stderr)
		if strings.Contains(lower, "not found") || strings.Contains(lower, "no such") {
			return containerStateMissing, nil
		}
		return containerStateMissing, fmt.Errorf("container inspect %s failed: %w: %s", name, err, stderr)
	}
	return parseAppleInspectState(stdout), nil
}

func parseAppleInspectState(raw string) containerState {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" {
		return containerStateMissing
	}
	var entries []struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(trimmed), &entries); err == nil && len(entries) > 0 {
		if strings.EqualFold(entries[0].Status, "running") {
			return containerStateRunning
		}
		return containerStateStopped
	}
	var single struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(trimmed), &single); err == nil && single.Status != "" {
		if strings.EqualFold(single.Status, "running") {
			return containerStateRunning
		}
		return containerStateStopped
	}
	if strings.Contains(strings.ToLower(trimmed), `"running"`) {
		return containerStateRunning
	}
	return containerStateStopped
}

func (a *appleRuntime) Exec(ctx context.Context, spec containerExecSpec, stdin io.Reader, stdout io.Writer, stderr io.Writer) error {
	args := appleExecArgs(spec)
	return runProcess(ctx, "container", args, processOptions{
		Stdin:  stdin,
		Stdout: stdout,
		Stderr: stderr,
	})
}

func (a *appleRuntime) Remove(ctx context.Context, name string) error {
	_, stderr, err := runProcessCapture(ctx, "container", "", "delete", "--force", name)
	if err != nil {
		lower := strings.ToLower(stderr)
		if strings.Contains(lower, "not found") || strings.Contains(lower, "no such") {
			return nil
		}
		if stderr != "" {
			return fmt.Errorf("container delete --force %s failed: %w: %s", name, err, stderr)
		}
		return fmt.Errorf("container delete --force %s failed: %w", name, err)
	}
	return nil
}

func appleRunArgs(spec containerStartSpec) []string {
	args := []string{"run", "-d", "--init", "--name", spec.Name}
	if spec.ReadOnlyRoot {
		args = append(args, "--read-only")
	}
	for _, tmpfs := range spec.Tmpfs {
		args = append(args, "--tmpfs", tmpfs)
	}
	if spec.SSH {
		args = append(args, "--ssh")
	}
	if spec.CPUs > 0 {
		args = append(args, "--cpus", strconv.Itoa(spec.CPUs))
	}
	if strings.TrimSpace(spec.Memory) != "" {
		args = append(args, "--memory", strings.TrimSpace(spec.Memory))
	}
	if spec.Workdir != "" {
		args = append(args, "-w", spec.Workdir)
	}
	for _, mount := range spec.Mounts {
		args = append(args, "-v", formatBindMount(mount))
	}
	for _, env := range spec.Env {
		args = append(args, "-e", env)
	}
	args = append(args, spec.Image)
	if len(spec.Command) > 0 {
		args = append(args, spec.Command...)
	} else {
		args = append(args, "sleep", "infinity")
	}
	return args
}

func appleExecArgs(spec containerExecSpec) []string {
	args := []string{"exec"}
	if spec.Interactive {
		args = append(args, "-i")
	}
	if spec.TTY {
		args = append(args, "-t")
	}
	if spec.Workdir != "" {
		args = append(args, "-w", spec.Workdir)
	}
	for _, env := range spec.Env {
		args = append(args, "-e", env)
	}
	args = append(args, spec.ContainerName)
	args = append(args, spec.Command...)
	return args
}

func formatBindMount(mount mountSpec) string {
	if mount.ReadOnly {
		return mount.Source + ":" + mount.Target + ":ro"
	}
	return mount.Source + ":" + mount.Target
}
