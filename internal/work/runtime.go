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
	defaultPidsLimit      = 4096
)

type containerState string

const (
	containerStateRunning containerState = "running"
	containerStatePaused  containerState = "paused"
	containerStateStopped containerState = "stopped"
	containerStateMissing containerState = "missing"
)

var errPauseUnsupported = errors.New("container pause unsupported")

type mountSpec struct {
	Source   string
	Target   string
	ReadOnly bool
	IsVolume bool
}

type containerStartSpec struct {
	Name         string
	Image        string
	User         string
	Workdir      string
	Home         string
	ReadOnlyRoot bool
	SSH          bool
	SSHRelayDir  string
	Network      string
	PidsLimit    int
	CPUs         int
	Memory       string
	Mounts       []mountSpec
	Ports        []portSpec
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

type containerEphemeralSpec struct {
	Image        string
	User         string
	Workdir      string
	Network      string
	ReadOnlyRoot bool
	PidsLimit    int
	Mounts       []mountSpec
	Tmpfs        []string
	Env          []string
	Command      []string
}

type buildImageOptions struct {
	Tag               string
	Containerfile     string
	ContextDir        string
	AllowGitHubSecret bool
}

type containerPauser interface {
	PauseContainer(ctx context.Context, name string) error
	UnpauseContainer(ctx context.Context, name string) error
}

type containerInstanceInspector interface {
	ContainerInstanceID(ctx context.Context, name string) (string, error)
}

type containerRuntime interface {
	Name() string
	Binary() string
	Available(ctx context.Context) error
	ImageExists(ctx context.Context, image string) (bool, error)
	ImageID(ctx context.Context, image string) (string, error)
	ContainerImageID(ctx context.Context, name string) (string, error)
	BuildImage(ctx context.Context, opts buildImageOptions, out io.Writer, errOut io.Writer) error
	StartContainer(ctx context.Context, spec containerStartSpec) error
	StopContainer(ctx context.Context, name string) error
	InspectState(ctx context.Context, name string) (containerState, error)
	InspectPorts(ctx context.Context, name string) ([]publishedPort, error)
	Exec(ctx context.Context, spec containerExecSpec, stdin io.Reader, stdout io.Writer, stderr io.Writer) error
	RunEphemeral(ctx context.Context, spec containerEphemeralSpec, stdout io.Writer, stderr io.Writer) error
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

func containerUserForOS(rtName string, goos string, uid int, gid int) string {
	if rtName != runtimeDocker || goos != "linux" {
		return ""
	}
	if uid <= 0 {
		return ""
	}
	return fmt.Sprintf("%d:%d", uid, gid)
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

func (d *dockerRuntime) ImageID(ctx context.Context, image string) (string, error) {
	stdout, stderr, err := runProcessCapture(ctx, "docker", "", "image", "inspect", "--format", "{{.Id}}", image)
	if err != nil {
		lower := strings.ToLower(stderr)
		if strings.Contains(lower, "no such") || strings.Contains(lower, "not found") {
			return "", nil
		}
		return "", fmt.Errorf("inspect docker image ID %s: %w: %s", image, err, stderr)
	}
	return strings.TrimSpace(stdout), nil
}

func (d *dockerRuntime) ContainerImageID(ctx context.Context, name string) (string, error) {
	stdout, stderr, err := runProcessCapture(ctx, "docker", "", "inspect", "--format", "{{.Image}}", name)
	if err != nil {
		lower := strings.ToLower(stderr)
		if strings.Contains(lower, "no such") || strings.Contains(lower, "not found") {
			return "", nil
		}
		return "", fmt.Errorf("inspect docker container image ID %s: %w: %s", name, err, stderr)
	}
	return strings.TrimSpace(stdout), nil
}

func (d *dockerRuntime) BuildImage(ctx context.Context, opts buildImageOptions, out io.Writer, errOut io.Writer) error {
	args := dockerBuildArgs(opts, detectGitHubTokenEnvVar())
	return runProcess(ctx, "docker", args, processOptions{Stdout: out, Stderr: errOut})
}

func dockerBuildArgs(opts buildImageOptions, ghTokenEnvVar string) []string {
	args := []string{"build"}
	if opts.AllowGitHubSecret && strings.TrimSpace(ghTokenEnvVar) != "" {
		args = append(args, "--secret", "id=github_token,env="+strings.TrimSpace(ghTokenEnvVar))
	}
	args = append(args, "-t", opts.Tag, "-f", opts.Containerfile, opts.ContextDir)
	return args
}

func detectGitHubTokenEnvVar() string {
	if strings.TrimSpace(os.Getenv("GITHUB_TOKEN")) != "" {
		return "GITHUB_TOKEN"
	}
	if strings.TrimSpace(os.Getenv("GH_TOKEN")) != "" {
		return "GH_TOKEN"
	}
	return ""
}

func (d *dockerRuntime) StartContainer(ctx context.Context, spec containerStartSpec) error {
	args := dockerRunArgs(spec, d.goos, d.sshAuthSock)
	_, stderr, err := runProcessCapture(ctx, "docker", "", args...)
	if err != nil {
		msg := fmt.Sprintf("docker run %s failed: %v", spec.Name, err)
		if stderr != "" {
			msg = fmt.Sprintf("docker run %s failed: %v: %s", spec.Name, err, stderr)
		}
		return newCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, msg, err)
	}
	return nil
}

func (d *dockerRuntime) StopContainer(ctx context.Context, name string) error {
	_, stderr, err := runProcessCapture(ctx, "docker", "", "stop", name)
	if err != nil {
		lower := strings.ToLower(stderr)
		if strings.Contains(lower, "no such") || strings.Contains(lower, "not found") || strings.Contains(lower, "is not running") {
			return nil
		}
		msg := fmt.Sprintf("docker stop %s failed: %v", name, err)
		if stderr != "" {
			msg = fmt.Sprintf("docker stop %s failed: %v: %s", name, err, stderr)
		}
		return newCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, msg, err)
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
		return containerStateMissing, newCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, fmt.Sprintf("docker inspect %s failed: %v: %s", name, err, stderr), err)
	}
	switch strings.ToLower(strings.TrimSpace(stdout)) {
	case "running":
		return containerStateRunning, nil
	case "paused":
		return containerStatePaused, nil
	default:
		return containerStateStopped, nil
	}
}

func (d *dockerRuntime) ContainerInstanceID(ctx context.Context, name string) (string, error) {
	stdout, stderr, err := runProcessCapture(ctx, "docker", "", "inspect", "--format", "{{.Id}}|{{.State.StartedAt}}", name)
	if err != nil {
		lower := strings.ToLower(stderr)
		if strings.Contains(lower, "no such") || strings.Contains(lower, "not found") {
			return "", nil
		}
		return "", newCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, fmt.Sprintf("docker inspect %s failed: %v: %s", name, err, stderr), err)
	}
	return strings.TrimSpace(stdout), nil
}

func (d *dockerRuntime) InspectPorts(ctx context.Context, name string) ([]publishedPort, error) {
	stdout, stderr, err := runProcessCapture(ctx, "docker", "", "port", name)
	if err != nil {
		lower := strings.ToLower(stderr)
		if strings.Contains(lower, "no such") || strings.Contains(lower, "not found") || strings.Contains(lower, "is not running") {
			return nil, nil
		}
		return nil, fmt.Errorf("docker port %s failed: %w: %s", name, err, stderr)
	}
	return parseDockerPortOutput(stdout), nil
}

func (d *dockerRuntime) Exec(ctx context.Context, spec containerExecSpec, stdin io.Reader, stdout io.Writer, stderr io.Writer) error {
	args := dockerExecArgs(spec)
	return runProcess(ctx, "docker", args, processOptions{
		Stdin:  stdin,
		Stdout: stdout,
		Stderr: stderr,
	})
}

func (d *dockerRuntime) RunEphemeral(ctx context.Context, spec containerEphemeralSpec, stdout io.Writer, stderr io.Writer) error {
	args := dockerEphemeralRunArgs(spec)
	return runProcess(ctx, "docker", args, processOptions{
		Stdout: stdout,
		Stderr: stderr,
	})
}

func (d *dockerRuntime) PauseContainer(ctx context.Context, name string) error {
	_, stderr, err := runProcessCapture(ctx, "docker", "", "pause", name)
	if err != nil {
		msg := fmt.Sprintf("docker pause %s failed: %v", name, err)
		if stderr != "" {
			msg = fmt.Sprintf("docker pause %s failed: %v: %s", name, err, stderr)
		}
		return newCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, msg, err)
	}
	return nil
}

func (d *dockerRuntime) UnpauseContainer(ctx context.Context, name string) error {
	_, stderr, err := runProcessCapture(ctx, "docker", "", "unpause", name)
	if err != nil {
		msg := fmt.Sprintf("docker unpause %s failed: %v", name, err)
		if stderr != "" {
			msg = fmt.Sprintf("docker unpause %s failed: %v: %s", name, err, stderr)
		}
		return newCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, msg, err)
	}
	return nil
}

func (d *dockerRuntime) Remove(ctx context.Context, name string) error {
	_, stderr, err := runProcessCapture(ctx, "docker", "", "rm", "-f", name)
	if err != nil {
		lower := strings.ToLower(stderr)
		if strings.Contains(lower, "no such") || strings.Contains(lower, "not found") {
			return nil
		}
		msg := fmt.Sprintf("docker rm -f %s failed: %v", name, err)
		if stderr != "" {
			msg = fmt.Sprintf("docker rm -f %s failed: %v: %s", name, err, stderr)
		}
		return newCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, msg, err)
	}
	return nil
}

func dockerRunArgs(spec containerStartSpec, goos string, sshAuthSock string) []string {
	pidsLimit := spec.PidsLimit
	if pidsLimit <= 0 {
		pidsLimit = defaultPidsLimit
	}
	args := []string{
		"run", "-d", "--init", "--name", spec.Name,
		"--security-opt", "no-new-privileges",
		"--cap-drop=ALL",
		"--pids-limit", strconv.Itoa(pidsLimit),
	}
	if strings.TrimSpace(spec.User) != "" {
		args = append(args, "--user", strings.TrimSpace(spec.User))
	}
	if netMode := strings.TrimSpace(spec.Network); netMode != "" && netMode != networkDefault {
		args = append(args, "--network", netMode)
	}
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
	for _, port := range spec.Ports {
		if validatePortNumber(port.ContainerPort) != nil {
			continue
		}
		// Strictly bind ephemeral host ports on loopback only (never 0.0.0.0).
		args = append(args, "-p", fmt.Sprintf("127.0.0.1::%d", port.ContainerPort))
	}
	if spec.SSH {
		switch goos {
		case "darwin":
			args = append(args,
				"-v", dockerHostSSHAuthSock+":"+dockerHostSSHAuthSock,
				"-e", "SSH_AUTH_SOCK="+dockerHostSSHAuthSock,
			)
		default:
			if strings.TrimSpace(spec.SSHRelayDir) != "" {
				args = append(args,
					"-v", strings.TrimSpace(spec.SSHRelayDir)+":"+containerSSHRelayDir,
				)
			} else if strings.TrimSpace(sshAuthSock) != "" {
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

func dockerEphemeralRunArgs(spec containerEphemeralSpec) []string {
	pidsLimit := spec.PidsLimit
	if pidsLimit <= 0 {
		pidsLimit = defaultPidsLimit
	}
	args := []string{
		"run", "--rm", "--init",
		"--security-opt", "no-new-privileges",
		"--cap-drop=ALL",
		"--pids-limit", strconv.Itoa(pidsLimit),
	}
	if strings.TrimSpace(spec.User) != "" {
		args = append(args, "--user", strings.TrimSpace(spec.User))
	}
	if netMode := strings.TrimSpace(spec.Network); netMode != "" && netMode != networkDefault {
		args = append(args, "--network", netMode)
	}
	if spec.ReadOnlyRoot {
		args = append(args, "--read-only")
	}
	for _, tmpfs := range spec.Tmpfs {
		args = append(args, "--tmpfs", tmpfs)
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
	args = append(args, spec.Command...)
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

func (a *appleRuntime) ImageID(ctx context.Context, image string) (string, error) {
	stdout, stderr, err := runProcessCapture(ctx, "container", "", "image", "inspect", image)
	if err != nil {
		lower := strings.ToLower(stderr)
		if strings.Contains(lower, "not found") || strings.Contains(lower, "no such") {
			return "", nil
		}
		return "", fmt.Errorf("inspect Apple container image ID %s: %w: %s", image, err, stderr)
	}
	return parseAppleImageInspectID(stdout), nil
}

func (a *appleRuntime) ContainerImageID(ctx context.Context, name string) (string, error) {
	stdout, stderr, err := runProcessCapture(ctx, "container", "", "inspect", name)
	if err != nil {
		lower := strings.ToLower(stderr)
		if strings.Contains(lower, "not found") || strings.Contains(lower, "no such") {
			return "", nil
		}
		return "", fmt.Errorf("inspect Apple container image ID %s: %w: %s", name, err, stderr)
	}
	id, ref := parseAppleContainerImageInspect(stdout)
	if id != "" {
		return id, nil
	}
	if ref != "" {
		return a.ImageID(ctx, ref)
	}
	return "", nil
}

type appleContainerImageInfo struct {
	ID         string                      `json:"id"`
	Digest     string                      `json:"digest"`
	Reference  string                      `json:"reference"`
	Descriptor appleImageInspectDescriptor `json:"descriptor"`
	Index      appleImageInspectDescriptor `json:"index"`
}

func (img appleContainerImageInfo) imageID() string {
	for _, candidate := range []string{
		img.Descriptor.Digest,
		img.Index.Digest,
		img.Digest,
		img.ID,
	} {
		if trimmed := strings.TrimSpace(candidate); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

type appleContainerInspectEntry struct {
	Image         appleContainerImageInfo `json:"image"`
	Configuration struct {
		Image appleContainerImageInfo `json:"image"`
	} `json:"configuration"`
}

func (e appleContainerInspectEntry) imageIDAndRef() (string, string) {
	if id := e.Configuration.Image.imageID(); id != "" {
		return id, strings.TrimSpace(e.Configuration.Image.Reference)
	}
	if id := e.Image.imageID(); id != "" {
		return id, strings.TrimSpace(e.Image.Reference)
	}
	if ref := strings.TrimSpace(e.Configuration.Image.Reference); ref != "" {
		return "", ref
	}
	return "", strings.TrimSpace(e.Image.Reference)
}

func parseAppleContainerImageInspect(raw string) (string, string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" {
		return "", ""
	}
	var entries []appleContainerInspectEntry
	if err := json.Unmarshal([]byte(trimmed), &entries); err == nil {
		for _, entry := range entries {
			if id, ref := entry.imageIDAndRef(); id != "" || ref != "" {
				return id, ref
			}
		}
		return "", ""
	}
	var single appleContainerInspectEntry
	if err := json.Unmarshal([]byte(trimmed), &single); err == nil {
		return single.imageIDAndRef()
	}
	return "", ""
}

type appleImageInspectDescriptor struct {
	Digest string `json:"digest"`
}

type appleImageInspectVariant struct {
	Digest     string                      `json:"digest"`
	Descriptor appleImageInspectDescriptor `json:"descriptor"`
	Config     appleImageInspectDescriptor `json:"config"`
}

type appleImageInspectEntry struct {
	ID         string                      `json:"id"`
	Digest     string                      `json:"digest"`
	Index      appleImageInspectDescriptor `json:"index"`
	Descriptor appleImageInspectDescriptor `json:"descriptor"`
	Variants   []appleImageInspectVariant  `json:"variants"`
}

func (e appleImageInspectEntry) imageID() string {
	for _, candidate := range []string{
		e.Index.Digest,
		e.Descriptor.Digest,
		e.Digest,
		e.ID,
	} {
		if trimmed := strings.TrimSpace(candidate); trimmed != "" {
			return trimmed
		}
	}
	for _, v := range e.Variants {
		for _, candidate := range []string{
			v.Descriptor.Digest,
			v.Config.Digest,
			v.Digest,
		} {
			if trimmed := strings.TrimSpace(candidate); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func parseAppleImageInspectID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" {
		return ""
	}
	var entries []appleImageInspectEntry
	if err := json.Unmarshal([]byte(trimmed), &entries); err == nil {
		for _, entry := range entries {
			if id := entry.imageID(); id != "" {
				return id
			}
		}
		return ""
	}
	var single appleImageInspectEntry
	if err := json.Unmarshal([]byte(trimmed), &single); err == nil {
		return single.imageID()
	}
	return ""
}

func (a *appleRuntime) BuildImage(ctx context.Context, opts buildImageOptions, out io.Writer, errOut io.Writer) error {
	args := []string{"build", "-t", opts.Tag, "-f", opts.Containerfile, opts.ContextDir}
	return runProcess(ctx, "container", args, processOptions{Stdout: out, Stderr: errOut})
}

func (a *appleRuntime) StartContainer(ctx context.Context, spec containerStartSpec) error {
	if len(spec.Ports) > 0 {
		resolved := make([]portSpec, len(spec.Ports))
		copy(resolved, spec.Ports)
		for i := range resolved {
			if resolved[i].HostPort == 0 && validatePortNumber(resolved[i].ContainerPort) == nil {
				hostPort, err := allocateEphemeralLoopbackPort()
				if err != nil {
					return fmt.Errorf("container run %s: %w", spec.Name, err)
				}
				resolved[i].HostPort = hostPort
			}
		}
		spec.Ports = resolved
	}
	args := appleRunArgs(spec)
	_, stderr, err := runProcessCapture(ctx, "container", "", args...)
	if err != nil {
		msg := fmt.Sprintf("container run %s failed: %v", spec.Name, err)
		if stderr != "" {
			msg = fmt.Sprintf("container run %s failed: %v: %s", spec.Name, err, stderr)
		}
		return newCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, msg, err)
	}
	return nil
}

func (a *appleRuntime) StopContainer(ctx context.Context, name string) error {
	_, stderr, err := runProcessCapture(ctx, "container", "", "stop", name)
	if err != nil {
		lower := strings.ToLower(stderr)
		if strings.Contains(lower, "not found") || strings.Contains(lower, "no such") || strings.Contains(lower, "not running") {
			return nil
		}
		msg := fmt.Sprintf("container stop %s failed: %v", name, err)
		if stderr != "" {
			msg = fmt.Sprintf("container stop %s failed: %v: %s", name, err, stderr)
		}
		return newCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, msg, err)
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
		return containerStateMissing, newCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, fmt.Sprintf("container inspect %s failed: %v: %s", name, err, stderr), err)
	}
	return parseAppleInspectState(stdout), nil
}

func (a *appleRuntime) ContainerInstanceID(ctx context.Context, name string) (string, error) {
	stdout, stderr, err := runProcessCapture(ctx, "container", "", "inspect", name)
	if err != nil {
		lower := strings.ToLower(stderr)
		if strings.Contains(lower, "not found") || strings.Contains(lower, "no such") {
			return "", nil
		}
		return "", newCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, fmt.Sprintf("container inspect %s failed: %v: %s", name, err, stderr), err)
	}
	return parseAppleContainerInstanceID(stdout), nil
}

type appleContainerInstanceEntry struct {
	ID            string          `json:"id"`
	StartedDate   json.RawMessage `json:"startedDate"`
	CreatedDate   json.RawMessage `json:"createdDate"`
	PID           json.RawMessage `json:"pid"`
	Configuration struct {
		ID string `json:"id"`
	} `json:"configuration"`
}

func normalizeAppleJSONScalar(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" || trimmed == `""` || trimmed == "0" {
		return ""
	}
	return trimmed
}

func (e appleContainerInstanceEntry) instanceID() string {
	started := normalizeAppleJSONScalar(e.StartedDate)
	created := normalizeAppleJSONScalar(e.CreatedDate)
	pid := normalizeAppleJSONScalar(e.PID)
	if started == "" && created == "" && pid == "" {
		return ""
	}
	id := strings.TrimSpace(e.Configuration.ID)
	if id == "" {
		id = strings.TrimSpace(e.ID)
	}
	return strings.Join([]string{id, started, created, pid}, "|")
}

func parseAppleContainerInstanceID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" {
		return ""
	}
	var entries []appleContainerInstanceEntry
	if err := json.Unmarshal([]byte(trimmed), &entries); err == nil {
		for _, entry := range entries {
			if id := entry.instanceID(); id != "" {
				return id
			}
		}
		return ""
	}
	var single appleContainerInstanceEntry
	if err := json.Unmarshal([]byte(trimmed), &single); err == nil {
		return single.instanceID()
	}
	return ""
}

func (a *appleRuntime) InspectPorts(ctx context.Context, name string) ([]publishedPort, error) {
	stdout, stderr, err := runProcessCapture(ctx, "container", "", "inspect", name)
	if err != nil {
		lower := strings.ToLower(stderr)
		if strings.Contains(lower, "not found") || strings.Contains(lower, "no such") {
			return nil, nil
		}
		return nil, fmt.Errorf("container inspect %s failed: %w: %s", name, err, stderr)
	}
	return parseAppleInspectPorts(stdout), nil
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

func (a *appleRuntime) RunEphemeral(ctx context.Context, spec containerEphemeralSpec, stdout io.Writer, stderr io.Writer) error {
	args := appleEphemeralRunArgs(spec)
	return runProcess(ctx, "container", args, processOptions{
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
		msg := fmt.Sprintf("container delete --force %s failed: %v", name, err)
		if stderr != "" {
			msg = fmt.Sprintf("container delete --force %s failed: %v: %s", name, err, stderr)
		}
		return newCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, msg, err)
	}
	return nil
}

func appleRunArgs(spec containerStartSpec) []string {
	args := []string{"run", "-d", "--init", "--name", spec.Name}
	if netMode := strings.TrimSpace(spec.Network); netMode != "" && netMode != networkDefault {
		args = append(args, "--network", netMode)
	}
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
		if mount.IsVolume {
			continue
		}
		args = append(args, "-v", formatBindMount(mount))
	}
	for _, port := range spec.Ports {
		if validatePortNumber(port.ContainerPort) != nil || validatePortNumber(port.HostPort) != nil {
			continue
		}
		// Strictly bind host ports on loopback only (never 0.0.0.0).
		args = append(args, "-p", fmt.Sprintf("127.0.0.1:%d:%d", port.HostPort, port.ContainerPort))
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

func appleEphemeralRunArgs(spec containerEphemeralSpec) []string {
	args := []string{"run", "--rm", "--init"}
	if netMode := strings.TrimSpace(spec.Network); netMode != "" && netMode != networkDefault {
		args = append(args, "--network", netMode)
	}
	if spec.ReadOnlyRoot {
		args = append(args, "--read-only")
	}
	for _, tmpfs := range spec.Tmpfs {
		args = append(args, "--tmpfs", tmpfs)
	}
	if spec.Workdir != "" {
		args = append(args, "-w", spec.Workdir)
	}
	for _, mount := range spec.Mounts {
		if mount.IsVolume {
			continue
		}
		args = append(args, "-v", formatBindMount(mount))
	}
	for _, env := range spec.Env {
		args = append(args, "-e", env)
	}
	args = append(args, spec.Image)
	args = append(args, spec.Command...)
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
	spec := mount.Source + ":" + mount.Target
	if mount.ReadOnly {
		spec += ":ro"
	}
	return spec
}
