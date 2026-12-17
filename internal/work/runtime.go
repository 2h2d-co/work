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
	"sort"
	"strconv"
	"strings"
	"unicode"
)

const (
	runtimeAuto   = "auto"
	runtimeDocker = "docker"
	runtimeApple  = "apple"

	dockerHostSSHAuthSock = "/run/host-services/ssh-auth.sock"
	defaultPidsLimit      = 4096

	labelWorkSessionID   = "work.session.id"
	labelWorkSessionName = "work.session.name"
	labelWorkStateRoot   = "work.state.root"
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
	Labels       map[string]string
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

type containerRuntime interface {
	Name() string
	Binary() string
	Available(ctx context.Context) error
	ImageExists(ctx context.Context, image string) (bool, error)
	BuildImage(ctx context.Context, opts buildImageOptions, out io.Writer, errOut io.Writer) error
	StartContainer(ctx context.Context, spec containerStartSpec) error
	InspectState(ctx context.Context, name string) (containerState, error)
	InspectPorts(ctx context.Context, name string) ([]publishedPort, error)
	InspectLabel(ctx context.Context, name string, key string) (string, error)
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
	if rtName != runtimeDocker || goos != "linux" || uid <= 0 {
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

// splitEnvForCLI extracts KEY names for `-e KEY` flags (never placing secret
// values on CLI argv) and returns the KEY=VALUE entries to pass in child env.
func splitEnvForCLI(env []string) (flagArgs []string, childEnv []string) {
	if len(env) == 0 {
		return nil, nil
	}
	flagArgs = make([]string, 0, len(env)*2)
	childEnv = make([]string, 0, len(env))
	seen := make(map[string]int, len(env))
	for _, entry := range env {
		key, val, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			continue
		}
		if idx, exists := seen[key]; exists {
			childEnv[idx] = key + "=" + val
			continue
		}
		seen[key] = len(childEnv)
		flagArgs = append(flagArgs, "-e", key)
		childEnv = append(childEnv, key+"="+val)
	}
	return flagArgs, childEnv
}

// dockerRuntime implements containerRuntime using the docker CLI.
type dockerRuntime struct {
	goos        string
	sshAuthSock string
}

func (d *dockerRuntime) Name() string   { return runtimeDocker }
func (d *dockerRuntime) Binary() string { return "docker" }

func isNotFoundStderr(stderr string) bool {
	lower := strings.ToLower(stderr)
	return strings.Contains(lower, "no such") || strings.Contains(lower, "not found")
}

func isNotRunningOrNotFound(stderr string) bool {
	return isNotFoundStderr(stderr) || strings.Contains(strings.ToLower(stderr), "not running")
}

func runtimeCmdErr(op string, name string, err error, stderr string) error {
	msg := fmt.Sprintf("%s %s failed: %v", op, name, err)
	if stderr != "" {
		msg = fmt.Sprintf("%s %s failed: %v: %s", op, name, err, stderr)
	}
	return newCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, msg, err)
}

func (d *dockerRuntime) Available(ctx context.Context) error {
	if _, err := exec.LookPath("docker"); err != nil {
		return fmt.Errorf("docker not found on PATH: %w", err)
	}
	_, stderr, err := runProcessCapture(ctx, "docker", "info", "--format", "{{.ServerVersion}}")
	if err != nil {
		if stderr != "" {
			return fmt.Errorf("docker daemon unavailable: %s", stderr)
		}
		return fmt.Errorf("docker daemon unavailable: %w", err)
	}
	return nil
}

func (d *dockerRuntime) ImageExists(ctx context.Context, image string) (bool, error) {
	if err := validateContainerImageRef("image", image); err != nil {
		return false, err
	}
	_, stderr, err := runProcessCapture(ctx, "docker", "image", "inspect", "--", image)
	if err == nil {
		return true, nil
	}
	if isNotFoundStderr(stderr) {
		return false, nil
	}
	return false, fmt.Errorf("inspect docker image %s: %w: %s", image, err, stderr)
}

func (d *dockerRuntime) BuildImage(ctx context.Context, opts buildImageOptions, out io.Writer, errOut io.Writer) error {
	if err := validateContainerImageRef("image tag", opts.Tag); err != nil {
		return err
	}
	args := dockerBuildArgs(opts, detectGitHubTokenEnvVar())
	return runProcess(ctx, "docker", args, processOptions{Stdout: out, Stderr: errOut})
}

func dockerBuildArgs(opts buildImageOptions, ghTokenEnvVar string) []string {
	args := []string{"build"}
	if opts.AllowGitHubSecret && strings.TrimSpace(ghTokenEnvVar) != "" {
		args = append(args, "--secret", "id=github_token,env="+strings.TrimSpace(ghTokenEnvVar))
	}
	args = append(args, "-t", opts.Tag, "-f", opts.Containerfile, "--", opts.ContextDir)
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

func validateMountSpecs(mounts []mountSpec) error {
	for _, m := range mounts {
		if strings.TrimSpace(m.Source) == "" {
			return errors.New("mount source must not be empty")
		}
		if err := validateHostMountPath("mount source", m.Source); err != nil {
			return err
		}
		if strings.TrimSpace(m.Target) == "" {
			return errors.New("mount target must not be empty")
		}
		if err := validateHostMountPath("mount target", m.Target); err != nil {
			return err
		}
	}
	return nil
}

func validateContainerLabelKey(key string) error {
	trimmed := strings.TrimSpace(key)
	if trimmed == "" || trimmed != key {
		return fmt.Errorf("container label key %q must not be empty or have surrounding whitespace", key)
	}
	for i := 0; i < len(key); i++ {
		b := key[i]
		if b == 0 || b < 0x20 || b == 0x7f || b == '=' {
			return fmt.Errorf("container label key %q must not contain '=' or control characters", key)
		}
	}
	for _, r := range key {
		if unicode.IsSpace(r) {
			return fmt.Errorf("container label key %q must not contain whitespace", key)
		}
	}
	return nil
}

func validateContainerLabels(labels map[string]string) error {
	for k, v := range labels {
		if err := validateContainerLabelKey(k); err != nil {
			return err
		}
		for i := 0; i < len(v); i++ {
			b := v[i]
			if b == 0 || b < 0x20 || b == 0x7f {
				return fmt.Errorf("container label %q value must not contain control characters", k)
			}
		}
	}
	return nil
}

func validateDockerStartSpec(spec containerStartSpec, sshAuthSock string) error {
	if err := validateContainerName(spec.Name); err != nil {
		return err
	}
	if err := validateContainerImageRef("image", spec.Image); err != nil {
		return err
	}
	if err := validateMountSpecs(spec.Mounts); err != nil {
		return err
	}
	if err := validateContainerLabels(spec.Labels); err != nil {
		return err
	}
	if strings.TrimSpace(spec.SSHRelayDir) != "" {
		if err := validateHostMountPath("SSHRelayDir", spec.SSHRelayDir); err != nil {
			return err
		}
	}
	if spec.SSH && strings.TrimSpace(sshAuthSock) != "" {
		if err := validateHostMountPath("SSH_AUTH_SOCK", sshAuthSock); err != nil {
			return err
		}
	}
	return nil
}

func validateAppleStartSpec(spec containerStartSpec) error {
	if err := validateContainerName(spec.Name); err != nil {
		return err
	}
	if err := validateContainerImageRef("image", spec.Image); err != nil {
		return err
	}
	if err := validateMountSpecs(spec.Mounts); err != nil {
		return err
	}
	if err := validateContainerLabels(spec.Labels); err != nil {
		return err
	}
	if strings.TrimSpace(spec.SSHRelayDir) != "" {
		if err := validateHostMountPath("SSHRelayDir", spec.SSHRelayDir); err != nil {
			return err
		}
	}
	return nil
}

func appendSortedLabelFlags(args []string, labels map[string]string) []string {
	if len(labels) == 0 {
		return args
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "--label", k+"="+labels[k])
	}
	return args
}

func (d *dockerRuntime) StartContainer(ctx context.Context, spec containerStartSpec) error {
	if err := validateDockerStartSpec(spec, d.sshAuthSock); err != nil {
		return err
	}
	envFile, cleanup, err := writeDockerEnvFile(dockerStartEnvEntries(spec, d.goos))
	if err != nil {
		return err
	}
	defer cleanup()
	args, extraEnv := dockerRunArgsWithEnvFile(spec, d.goos, envFile)
	_, stderr, err := runProcessCaptureWithEnv(ctx, "docker", mergeChildProcessEnv(os.Environ(), extraEnv), args...)
	if err != nil {
		return runtimeCmdErr("docker run", spec.Name, err, stderr)
	}
	return nil
}

func (d *dockerRuntime) InspectState(ctx context.Context, name string) (containerState, error) {
	if err := validateContainerName(name); err != nil {
		return containerStateMissing, err
	}
	stdout, stderr, err := runProcessCapture(ctx, "docker", "inspect", "--type", "container", "--format", "{{.State.Status}}", "--", name)
	if err != nil {
		if isNotFoundStderr(stderr) {
			return containerStateMissing, nil
		}
		return containerStateMissing, runtimeCmdErr("docker inspect", name, err, stderr)
	}
	if strings.EqualFold(strings.TrimSpace(stdout), "running") {
		return containerStateRunning, nil
	}
	return containerStateStopped, nil
}

func (d *dockerRuntime) InspectLabel(ctx context.Context, name string, key string) (string, error) {
	if err := validateContainerName(name); err != nil {
		return "", err
	}
	if err := validateContainerLabelKey(key); err != nil {
		return "", err
	}
	format := fmt.Sprintf("{{index .Config.Labels %s}}", strconv.Quote(key))
	stdout, stderr, err := runProcessCapture(ctx, "docker", "inspect", "--type", "container", "--format", format, "--", name)
	if err != nil {
		if isNotFoundStderr(stderr) {
			return "", nil
		}
		return "", runtimeCmdErr("docker inspect", name, err, stderr)
	}
	val := strings.TrimSpace(stdout)
	if val == "<no value>" {
		return "", nil
	}
	return val, nil
}

func (d *dockerRuntime) InspectPorts(ctx context.Context, name string) ([]publishedPort, error) {
	if err := validateContainerName(name); err != nil {
		return nil, err
	}
	stdout, stderr, err := runProcessCapture(ctx, "docker", "port", "--", name)
	if err != nil {
		if isNotRunningOrNotFound(stderr) {
			return nil, nil
		}
		return nil, fmt.Errorf("docker port %s failed: %w: %s", name, err, stderr)
	}
	return parseDockerPortOutput(stdout), nil
}

func (d *dockerRuntime) Exec(ctx context.Context, spec containerExecSpec, stdin io.Reader, stdout io.Writer, stderr io.Writer) error {
	if err := validateContainerName(spec.ContainerName); err != nil {
		return err
	}
	envFile, cleanup, err := writeDockerEnvFile(spec.Env)
	if err != nil {
		return err
	}
	defer cleanup()
	args, extraEnv := commonExecArgsWithEnvFile(spec, envFile)
	return runProcess(ctx, "docker", args, processOptions{
		Env:    mergeChildProcessEnv(os.Environ(), extraEnv),
		Stdin:  stdin,
		Stdout: stdout,
		Stderr: stderr,
	})
}

func (d *dockerRuntime) RunEphemeral(ctx context.Context, spec containerEphemeralSpec, stdout io.Writer, stderr io.Writer) error {
	if err := validateContainerImageRef("image", spec.Image); err != nil {
		return err
	}
	if err := validateMountSpecs(spec.Mounts); err != nil {
		return err
	}
	envFile, cleanup, err := writeDockerEnvFile(spec.Env)
	if err != nil {
		return err
	}
	defer cleanup()
	args, extraEnv := dockerEphemeralRunArgsWithEnvFile(spec, envFile)
	return runProcess(ctx, "docker", args, processOptions{
		Env:    mergeChildProcessEnv(os.Environ(), extraEnv),
		Stdout: stdout,
		Stderr: stderr,
	})
}

func (d *dockerRuntime) Remove(ctx context.Context, name string) error {
	if err := validateContainerName(name); err != nil {
		return err
	}
	_, stderr, err := runProcessCapture(ctx, "docker", "rm", "-f", "--", name)
	if err != nil && !isNotFoundStderr(stderr) {
		return runtimeCmdErr("docker rm -f", name, err, stderr)
	}
	return nil
}

func appendCommonRunFlags(args []string, network string, readOnlyRoot bool, tmpfs []string, cpus int, memory string, workdir string, mounts []mountSpec) []string {
	if netMode := strings.TrimSpace(network); netMode != "" && netMode != networkDefault {
		args = append(args, "--network", netMode)
	}
	if readOnlyRoot {
		args = append(args, "--read-only")
	}
	for _, t := range tmpfs {
		args = append(args, "--tmpfs", t)
	}
	if cpus > 0 {
		args = append(args, "--cpus", strconv.Itoa(cpus))
	}
	if strings.TrimSpace(memory) != "" {
		args = append(args, "--memory", strings.TrimSpace(memory))
	}
	if workdir != "" {
		args = append(args, "-w", workdir)
	}
	for _, mount := range mounts {
		args = append(args, "-v", formatBindMount(mount))
	}
	return args
}

// writeDockerEnvFile writes single-line KEY=VALUE entries to a private 0600
// temporary file for `docker --env-file`, preventing container env vars such as
// HOME and PATH from clobbering the host docker CLI's own environment (e.g.
// docker context config) while keeping secret values off CLI argv.
func writeDockerEnvFile(envEntries []string) (string, func(), error) {
	var buf strings.Builder
	for _, entry := range envEntries {
		if entry == "" || strings.ContainsAny(entry, "\r\n\x00") {
			continue
		}
		buf.WriteString(entry)
		buf.WriteByte('\n')
	}
	if buf.Len() == 0 {
		return "", func() {}, nil
	}
	f, err := os.CreateTemp("", "work-docker-env-*")
	if err != nil {
		return "", nil, fmt.Errorf("create docker env file: %w", err)
	}
	name := f.Name()
	cleanup := func() { _ = os.Remove(name) }
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		cleanup()
		return "", nil, fmt.Errorf("chmod docker env file: %w", err)
	}
	if _, err := f.WriteString(buf.String()); err != nil {
		_ = f.Close()
		cleanup()
		return "", nil, fmt.Errorf("write docker env file: %w", err)
	}
	if err := f.Close(); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("close docker env file: %w", err)
	}
	return name, cleanup, nil
}

func splitEnvForDockerEnvFile(envEntries []string, envFile string) ([]string, []string) {
	if envFile == "" {
		return splitEnvForCLI(envEntries)
	}
	var multiline []string
	for _, entry := range envEntries {
		if entry != "" && strings.ContainsAny(entry, "\r\n") && !strings.ContainsRune(entry, '\x00') {
			multiline = append(multiline, entry)
		}
	}
	flags := []string{"--env-file", envFile}
	extraFlags, extraEnv := splitEnvForCLI(multiline)
	flags = append(flags, extraFlags...)
	return flags, extraEnv
}

func appendRunTail(args []string, envEntries []string, envFile string, image string, command []string, defaultSleep bool) ([]string, []string) {
	envFlags, extraEnv := splitEnvForDockerEnvFile(envEntries, envFile)
	args = append(args, envFlags...)
	args = append(args, image)
	if len(command) > 0 {
		args = append(args, command...)
	} else if defaultSleep {
		args = append(args, "sleep", "infinity")
	}
	return args, extraEnv
}

func dockerStartEnvEntries(spec containerStartSpec, goos string) []string {
	envEntries := append([]string(nil), spec.Env...)
	if spec.SSH && goos == "darwin" {
		envEntries = append(envEntries, "SSH_AUTH_SOCK="+dockerHostSSHAuthSock)
	}
	return envEntries
}

func dockerRunArgs(spec containerStartSpec, goos string) ([]string, []string) {
	return dockerRunArgsWithEnvFile(spec, goos, "")
}

func dockerRunArgsWithEnvFile(spec containerStartSpec, goos string, envFile string) ([]string, []string) {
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
	args = appendSortedLabelFlags(args, spec.Labels)
	if strings.TrimSpace(spec.User) != "" {
		args = append(args, "--user", strings.TrimSpace(spec.User))
	}
	args = appendCommonRunFlags(args, spec.Network, spec.ReadOnlyRoot, spec.Tmpfs, spec.CPUs, spec.Memory, spec.Workdir, spec.Mounts)
	for _, port := range spec.Ports {
		if validatePortNumber(port.ContainerPort) != nil {
			continue
		}
		args = append(args, "-p", fmt.Sprintf("127.0.0.1::%d", port.ContainerPort))
	}

	envEntries := dockerStartEnvEntries(spec, goos)
	if spec.SSH {
		switch goos {
		case "darwin":
			args = append(args, "-v", dockerHostSSHAuthSock+":"+dockerHostSSHAuthSock)
		default:
			if strings.TrimSpace(spec.SSHRelayDir) != "" {
				args = append(args, "-v", strings.TrimSpace(spec.SSHRelayDir)+":"+containerSSHRelayDir)
			}
		}
	}
	return appendRunTail(args, envEntries, envFile, spec.Image, spec.Command, true)
}

func dockerEphemeralRunArgsWithEnvFile(spec containerEphemeralSpec, envFile string) ([]string, []string) {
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
	args = appendCommonRunFlags(args, spec.Network, spec.ReadOnlyRoot, spec.Tmpfs, 0, "", spec.Workdir, spec.Mounts)
	return appendRunTail(args, spec.Env, envFile, spec.Image, spec.Command, false)
}

func commonExecArgs(spec containerExecSpec) ([]string, []string) {
	return commonExecArgsWithEnvFile(spec, "")
}

func commonExecArgsWithEnvFile(spec containerExecSpec, envFile string) ([]string, []string) {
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
	envFlags, extraEnv := splitEnvForDockerEnvFile(spec.Env, envFile)
	args = append(args, envFlags...)
	args = append(args, spec.ContainerName)
	args = append(args, spec.Command...)
	return args, extraEnv
}

// appleRuntime implements containerRuntime using Apple's `container` CLI.
type appleRuntime struct{}

func (a *appleRuntime) Name() string   { return runtimeApple }
func (a *appleRuntime) Binary() string { return "container" }

func (a *appleRuntime) Available(ctx context.Context) error {
	if _, err := exec.LookPath("container"); err != nil {
		return fmt.Errorf("container CLI not found on PATH: %w", err)
	}
	_, stderr, err := runProcessCapture(ctx, "container", "system", "status")
	if err != nil {
		if stderr != "" {
			return fmt.Errorf("apple container system unavailable: %s", stderr)
		}
		return fmt.Errorf("apple container system unavailable: %w", err)
	}
	return nil
}

func (a *appleRuntime) ImageExists(ctx context.Context, image string) (bool, error) {
	if err := validateContainerImageRef("image", image); err != nil {
		return false, err
	}
	_, stderr, err := runProcessCapture(ctx, "container", "image", "inspect", image)
	if err == nil {
		return true, nil
	}
	if isNotFoundStderr(stderr) {
		return false, nil
	}
	return false, fmt.Errorf("inspect Apple container image %s: %w: %s", image, err, stderr)
}

func (a *appleRuntime) BuildImage(ctx context.Context, opts buildImageOptions, out io.Writer, errOut io.Writer) error {
	if err := validateContainerImageRef("image tag", opts.Tag); err != nil {
		return err
	}
	args := []string{"build", "-t", opts.Tag, "-f", opts.Containerfile, opts.ContextDir}
	return runProcess(ctx, "container", args, processOptions{Stdout: out, Stderr: errOut})
}

func (a *appleRuntime) StartContainer(ctx context.Context, spec containerStartSpec) error {
	if err := validateAppleStartSpec(spec); err != nil {
		return err
	}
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
	args, extraEnv := appleRunArgs(spec)
	_, stderr, err := runProcessCaptureWithEnv(ctx, "container", mergeChildProcessEnv(os.Environ(), extraEnv), args...)
	if err != nil {
		return runtimeCmdErr("container run", spec.Name, err, stderr)
	}
	return nil
}

func (a *appleRuntime) InspectState(ctx context.Context, name string) (containerState, error) {
	if err := validateContainerName(name); err != nil {
		return containerStateMissing, err
	}
	stdout, stderr, err := runProcessCapture(ctx, "container", "inspect", name)
	if err != nil {
		if isNotFoundStderr(stderr) {
			return containerStateMissing, nil
		}
		return containerStateMissing, runtimeCmdErr("container inspect", name, err, stderr)
	}
	return parseAppleInspectState(stdout), nil
}

func (a *appleRuntime) InspectPorts(ctx context.Context, name string) ([]publishedPort, error) {
	if err := validateContainerName(name); err != nil {
		return nil, err
	}
	stdout, stderr, err := runProcessCapture(ctx, "container", "inspect", name)
	if err != nil {
		if isNotFoundStderr(stderr) {
			return nil, nil
		}
		return nil, fmt.Errorf("container inspect %s failed: %w: %s", name, err, stderr)
	}
	return parseAppleInspectPorts(stdout), nil
}

func (a *appleRuntime) InspectLabel(ctx context.Context, name string, key string) (string, error) {
	if err := validateContainerName(name); err != nil {
		return "", err
	}
	if err := validateContainerLabelKey(key); err != nil {
		return "", err
	}
	stdout, stderr, err := runProcessCapture(ctx, "container", "inspect", name)
	if err != nil {
		if isNotFoundStderr(stderr) {
			return "", nil
		}
		return "", runtimeCmdErr("container inspect", name, err, stderr)
	}
	return parseAppleInspectLabel(stdout, key), nil
}

func parseAppleInspectLabel(raw string, key string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" {
		return ""
	}
	type appleLabelEntry struct {
		Labels        map[string]string `json:"labels"`
		Configuration struct {
			Labels map[string]string `json:"labels"`
		} `json:"configuration"`
	}
	var entries []appleLabelEntry
	if err := json.Unmarshal([]byte(trimmed), &entries); err != nil {
		var single appleLabelEntry
		if singleErr := json.Unmarshal([]byte(trimmed), &single); singleErr != nil {
			return ""
		}
		entries = []appleLabelEntry{single}
	}
	if len(entries) == 0 {
		return ""
	}
	if val, ok := entries[0].Configuration.Labels[key]; ok {
		return val
	}
	return entries[0].Labels[key]
}

func parseAppleInspectState(raw string) containerState {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" {
		return containerStateMissing
	}
	type statusEntry struct {
		Status string `json:"status"`
	}
	var entries []statusEntry
	if err := json.Unmarshal([]byte(trimmed), &entries); err == nil && len(entries) > 0 {
		if strings.EqualFold(entries[0].Status, "running") {
			return containerStateRunning
		}
		return containerStateStopped
	}
	var single statusEntry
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
	if err := validateContainerName(spec.ContainerName); err != nil {
		return err
	}
	args, extraEnv := commonExecArgs(spec)
	return runProcess(ctx, "container", args, processOptions{
		Env:    mergeChildProcessEnv(os.Environ(), extraEnv),
		Stdin:  stdin,
		Stdout: stdout,
		Stderr: stderr,
	})
}

func (a *appleRuntime) RunEphemeral(ctx context.Context, spec containerEphemeralSpec, stdout io.Writer, stderr io.Writer) error {
	if err := validateContainerImageRef("image", spec.Image); err != nil {
		return err
	}
	if err := validateMountSpecs(spec.Mounts); err != nil {
		return err
	}
	args, extraEnv := appleEphemeralRunArgs(spec)
	return runProcess(ctx, "container", args, processOptions{
		Env:    mergeChildProcessEnv(os.Environ(), extraEnv),
		Stdout: stdout,
		Stderr: stderr,
	})
}

func (a *appleRuntime) Remove(ctx context.Context, name string) error {
	if err := validateContainerName(name); err != nil {
		return err
	}
	_, stderr, err := runProcessCapture(ctx, "container", "delete", "--force", name)
	if err != nil && !isNotFoundStderr(stderr) {
		return runtimeCmdErr("container delete --force", name, err, stderr)
	}
	return nil
}

func appleRunArgs(spec containerStartSpec) ([]string, []string) {
	args := []string{"run", "-d", "--init", "--name", spec.Name}
	args = appendSortedLabelFlags(args, spec.Labels)
	if spec.SSH {
		args = append(args, "--ssh")
	}
	args = appendCommonRunFlags(args, spec.Network, spec.ReadOnlyRoot, spec.Tmpfs, spec.CPUs, spec.Memory, spec.Workdir, spec.Mounts)
	for _, port := range spec.Ports {
		if validatePortNumber(port.ContainerPort) != nil || validatePortNumber(port.HostPort) != nil {
			continue
		}
		args = append(args, "-p", fmt.Sprintf("127.0.0.1:%d:%d", port.HostPort, port.ContainerPort))
	}
	return appendRunTail(args, spec.Env, "", spec.Image, spec.Command, true)
}

func appleEphemeralRunArgs(spec containerEphemeralSpec) ([]string, []string) {
	args := appendCommonRunFlags([]string{"run", "--rm", "--init"}, spec.Network, spec.ReadOnlyRoot, spec.Tmpfs, 0, "", spec.Workdir, spec.Mounts)
	return appendRunTail(args, spec.Env, "", spec.Image, spec.Command, false)
}

func formatBindMount(mount mountSpec) string {
	spec := mount.Source + ":" + mount.Target
	if mount.ReadOnly {
		spec += ":ro"
	}
	return spec
}
