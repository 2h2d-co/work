package work

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

const (
	containerSSHRelayDir             = "/run/work-ssh"
	sampleSSHRelaySocketName         = "s-12345678"
	linuxUnsignedGitConfigParameters = "'commit.gpgsign=false' 'tag.gpgsign=false'"

	defaultImageUID = 1000
	defaultImageGID = 1000
)

func maxSSHRelaySocketPathLen() int {
	return len(unix.RawSockaddrUnix{}.Path) - 1
}

func sessionSSHRelayShortID(session SessionSpec) string {
	if id := strings.TrimSpace(session.SessionID); len(id) >= 16 {
		return id[:16]
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(session.Name) + "\x00" + strings.TrimSpace(session.SessionID)))
	return hex.EncodeToString(sum[:8])
}

func openPrivateSSHRelayRoot(runDir string, label string) (*os.Root, error) {
	cleanRunDir := filepath.Clean(strings.TrimSpace(runDir))
	if cleanRunDir == "" || cleanRunDir == "." {
		return nil, fmt.Errorf("%s path is required", label)
	}
	parentDir := filepath.Dir(cleanRunDir)
	if err := os.MkdirAll(parentDir, 0o700); err != nil {
		return nil, fmt.Errorf("create ssh relay parent directory %s: %w", parentDir, err)
	}
	if err := ensurePrivateDir(parentDir, "ssh relay parent directory"); err != nil {
		return nil, err
	}
	parentRoot, err := openRealDirRoot(parentDir, "ssh relay parent directory")
	if err != nil {
		return nil, err
	}
	defer func() { _ = parentRoot.Close() }()

	leaf := filepath.Base(cleanRunDir)
	if err := validateRootEntryName(leaf); err != nil {
		return nil, fmt.Errorf("invalid %s %s: %w", label, runDir, err)
	}
	if _, lstatErr := parentRoot.Lstat(leaf); errors.Is(lstatErr, os.ErrNotExist) {
		if mkErr := parentRoot.Mkdir(leaf, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return nil, fmt.Errorf("create %s %s: %w", label, runDir, mkErr)
		}
	} else if lstatErr != nil {
		return nil, fmt.Errorf("stat %s %s: %w", label, runDir, lstatErr)
	}
	runRoot, err := openRealSubdirRoot(parentRoot, leaf, label)
	if err != nil {
		return nil, err
	}
	info, err := runRoot.Lstat(".")
	if err != nil {
		_ = runRoot.Close()
		return nil, fmt.Errorf("stat %s %s: %w", label, runDir, err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		_ = runRoot.Close()
		return nil, fmt.Errorf("%s %s owner could not be determined", label, runDir)
	}
	if ownerUID, currentUID := int(stat.Uid), os.Getuid(); ownerUID != currentUID {
		_ = runRoot.Close()
		return nil, fmt.Errorf("%s %s is owned by uid %d, want uid %d", label, runDir, ownerUID, currentUID)
	}
	if info.Mode().Perm()&0o077 != 0 {
		if err := runRoot.Chmod(".", 0o700); err != nil {
			_ = runRoot.Close()
			return nil, fmt.Errorf("chmod %s %s: %w", label, runDir, err)
		}
	}
	return runRoot, nil
}

// sessionSSHRelayDir returns the per-session SSH relay directory strictly
// inside <state.root>/r/<16hex> (derived from the persisted 128-bit SessionID).
// It never falls back outside state.root; if the resulting Unix domain socket
// path would exceed the OS sun_path limit, it fails closed with an actionable error.
func sessionSSHRelayDir(stateRoot string, session SessionSpec) (string, error) {
	trimmedRoot := strings.TrimSpace(stateRoot)
	if trimmedRoot == "" {
		return "", newCLIError(ExitUsage, ErrCodeConfigError, "state.root is required for SSH agent relay", nil)
	}
	if err := validateHostMountPath("state.root", trimmedRoot); err != nil {
		return "", wrapCLIError(ExitUsage, ErrCodeConfigError, err)
	}
	cleanRoot := filepath.Clean(trimmedRoot)
	shortID := sessionSSHRelayShortID(session)
	dir := filepath.Join(cleanRoot, "r", shortID)
	samplePath := filepath.Join(dir, sampleSSHRelaySocketName)
	maxLen := maxSSHRelaySocketPathLen()
	if len(samplePath) > maxLen {
		return "", newCLIError(
			ExitUsage,
			ErrCodeConfigError,
			fmt.Sprintf(
				"ssh relay socket path under state.root %q exceeds the %d-byte Unix domain socket limit (%d bytes); configure a shorter state.root in config.toml",
				cleanRoot, maxLen, len(samplePath),
			),
			nil,
		)
	}
	return dir, nil
}

func cleanupSessionSSHRelayDir(stateRoot string, session SessionSpec) {
	if strings.TrimSpace(session.Name) == "" {
		return
	}
	if runDir, err := sessionSSHRelayDir(stateRoot, session); err == nil {
		_ = os.RemoveAll(runDir)
	}
}

func isLinuxDockerSSHRelay(goos string, rtName string, sshEnabled bool) bool {
	return goos == "linux" && rtName == runtimeDocker && sshEnabled
}

func prepareLinuxSSHRelayDir(goos string, rtName string, sshEnabled bool, stateRoot string, session SessionSpec) (string, error) {
	if !isLinuxDockerSSHRelay(goos, rtName, sshEnabled) || strings.TrimSpace(session.Name) == "" {
		return "", nil
	}
	runDir, err := sessionSSHRelayDir(stateRoot, session)
	if err != nil {
		return "", err
	}
	if err := validateHostMountPath("ssh relay directory", runDir); err != nil {
		return "", wrapCLIError(ExitUsage, ErrCodeConfigError, err)
	}
	if err := validateWritableMountRule([]mountSpec{
		{Source: runDir, Target: containerSSHRelayDir, ReadOnly: false},
	}, stateRoot); err != nil {
		return "", err
	}
	runRoot, err := openPrivateSSHRelayRoot(runDir, "session ssh relay directory")
	if err != nil {
		return "", err
	}
	_ = runRoot.Close()
	return runDir, nil
}

func prepareLinuxIdentityMounts(
	goos string,
	rtName string,
	uid int,
	gid int,
	sessionDir string,
	containerHome string,
	shell string,
) ([]mountSpec, error) {
	if goos != "linux" || rtName != runtimeDocker || uid <= 0 || (uid == defaultImageUID && gid == defaultImageGID) {
		return nil, nil
	}
	if strings.TrimSpace(sessionDir) == "" {
		return nil, errors.New("session directory is required for Linux identity mounts")
	}
	home := containerHome
	if home == "" {
		home = defaultContainerHome
	}
	sh := shell
	if sh == "" {
		sh = "/bin/bash"
	}

	passwdContent, err := renderLinuxPasswd(uid, gid, home, sh)
	if err != nil {
		return nil, err
	}
	groupContent := renderLinuxGroup(gid)

	etcDir := filepath.Join(sessionDir, "etc")
	if err := os.MkdirAll(etcDir, 0o700); err != nil {
		return nil, fmt.Errorf("create session etc dir %s: %w", etcDir, err)
	}

	passwdPath := filepath.Join(etcDir, "passwd")
	if err := atomicWritePrivateFile(passwdPath, []byte(passwdContent)); err != nil {
		return nil, fmt.Errorf("write session passwd: %w", err)
	}
	groupPath := filepath.Join(etcDir, "group")
	if err := atomicWritePrivateFile(groupPath, []byte(groupContent)); err != nil {
		return nil, fmt.Errorf("write session group: %w", err)
	}

	return []mountSpec{
		{Source: passwdPath, Target: "/etc/passwd", ReadOnly: true},
		{Source: groupPath, Target: "/etc/group", ReadOnly: true},
	}, nil
}

type linuxIDEntry struct {
	id   int
	line string
}

func renderLinuxIDTable(defaults []linuxIDEntry, skipID int, customLine string) string {
	var b strings.Builder
	for _, entry := range defaults {
		if entry.id == skipID {
			continue
		}
		b.WriteString(entry.line)
		b.WriteByte('\n')
	}
	b.WriteString(customLine)
	b.WriteByte('\n')
	return b.String()
}

func renderLinuxPasswd(uid int, gid int, containerHome string, shell string) (string, error) {
	if err := validateContainerHomePath("container.home", containerHome); err != nil {
		return "", err
	}
	if err := validateContainerShell("container.shell", shell); err != nil {
		return "", err
	}
	defaults := []linuxIDEntry{
		{0, "root:x:0:0:root:/root:/bin/bash"},
		{1, "daemon:x:1:1:daemon:/usr/sbin:/usr/sbin/nologin"},
		{2, "bin:x:2:2:bin:/bin:/usr/sbin/nologin"},
		{3, "sys:x:3:3:sys:/dev:/usr/sbin/nologin"},
		{65534, "nobody:x:65534:65534:nobody:/nonexistent:/usr/sbin/nologin"},
	}
	return renderLinuxIDTable(defaults, uid, fmt.Sprintf("work:x:%d:%d::%s:%s", uid, gid, path.Clean(strings.TrimSpace(containerHome)), shell)), nil
}

func renderLinuxGroup(gid int) string {
	defaults := []linuxIDEntry{
		{0, "root:x:0:"},
		{1, "daemon:x:1:"},
		{2, "bin:x:2:"},
		{3, "sys:x:3:"},
		{65534, "nogroup:x:65534:"},
	}
	return renderLinuxIDTable(defaults, gid, fmt.Sprintf("work:x:%d:", gid))
}

type sshAgentRelay struct {
	sockName          string
	containerSockPath string
	runRoot           *os.Root
	listener          net.Listener
	done              chan struct{}
	wg                sync.WaitGroup
	stopOnce          sync.Once
}

func newSSHRelaySocketName() (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate ssh relay socket name: %w", err)
	}
	return "s-" + hex.EncodeToString(b[:]), nil
}

func startSSHAgentRelay(sessionRunDir string, hostAuthSock string) (*sshAgentRelay, error) {
	runDir := strings.TrimSpace(sessionRunDir)
	upstream := strings.TrimSpace(hostAuthSock)
	if runDir == "" {
		return nil, errors.New("ssh relay run directory is required")
	}
	if err := validateHostMountPath("ssh relay directory", runDir); err != nil {
		return nil, err
	}
	if upstream == "" {
		return nil, errors.New("host SSH_AUTH_SOCK path is required")
	}
	if err := validateHostMountPath("SSH_AUTH_SOCK", upstream); err != nil {
		return nil, err
	}
	cleanUpstream := filepath.Clean(upstream)
	if !filepath.IsAbs(cleanUpstream) {
		return nil, fmt.Errorf("host SSH_AUTH_SOCK %q must be an absolute path", upstream)
	}
	runRoot, err := openPrivateSSHRelayRoot(runDir, "ssh relay directory")
	if err != nil {
		return nil, err
	}

	sockName, err := newSSHRelaySocketName()
	if err != nil {
		_ = runRoot.Close()
		return nil, err
	}
	sockPath := filepath.Join(runDir, sockName)
	if maxLen := maxSSHRelaySocketPathLen(); len(sockPath) > maxLen {
		_ = runRoot.Close()
		return nil, newCLIError(
			ExitUsage,
			ErrCodeConfigError,
			fmt.Sprintf(
				"ssh relay socket path %q exceeds the %d-byte Unix domain socket limit (%d bytes); configure a shorter state.root in config.toml",
				sockPath, maxLen, len(sockPath),
			),
			nil,
		)
	}
	containerSockPath := path.Join(containerSSHRelayDir, sockName)

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		_ = runRoot.Close()
		return nil, fmt.Errorf("listen on ssh relay socket %s: %w", sockPath, err)
	}
	if ul, ok := ln.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}

	cleanupOnErr := func(cause error) (*sshAgentRelay, error) {
		_ = ln.Close()
		_ = runRoot.Remove(sockName)
		_ = runRoot.Close()
		return nil, cause
	}
	sockInfo, lstatErr := runRoot.Lstat(sockName)
	if lstatErr != nil {
		return cleanupOnErr(fmt.Errorf("stat ssh relay socket %s: %w", sockPath, lstatErr))
	}
	if sockInfo.Mode()&os.ModeSymlink != 0 || sockInfo.Mode()&os.ModeSocket == 0 {
		return cleanupOnErr(fmt.Errorf("ssh relay socket %s is not a unix socket", sockPath))
	}
	if err := runRoot.Chmod(sockName, 0o600); err != nil {
		return cleanupOnErr(fmt.Errorf("chmod ssh relay socket %s: %w", sockPath, err))
	}

	relay := &sshAgentRelay{
		sockName:          sockName,
		containerSockPath: containerSockPath,
		runRoot:           runRoot,
		listener:          ln,
		done:              make(chan struct{}),
	}
	relay.wg.Add(1)
	go relay.acceptLoop(cleanUpstream)
	return relay, nil
}

func (r *sshAgentRelay) acceptLoop(hostAuthSock string) {
	defer r.wg.Done()
	upstreamAddr := &net.UnixAddr{Name: hostAuthSock, Net: "unix"}
	for {
		clientConn, err := r.listener.Accept()
		if err != nil {
			select {
			case <-r.done:
				return
			default:
			}
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		r.wg.Add(1)
		go func(c net.Conn) {
			defer r.wg.Done()
			upstreamConn, dialErr := net.DialUnix("unix", nil, upstreamAddr)
			if dialErr != nil {
				_ = c.Close()
				return
			}
			relayUnixConn(c, upstreamConn, r.done)
		}(clientConn)
	}
}

func relayUnixConn(client net.Conn, upstream net.Conn, done <-chan struct{}) {
	defer func() { _ = client.Close() }()
	defer func() { _ = upstream.Close() }()

	connDone := make(chan struct{})
	defer close(connDone)
	go func() {
		select {
		case <-done:
			_ = client.Close()
			_ = upstream.Close()
		case <-connDone:
		}
	}()

	var copyWG sync.WaitGroup
	copyWG.Add(2)
	go func() {
		defer copyWG.Done()
		_, _ = io.Copy(upstream, client)
		if uc, ok := upstream.(*net.UnixConn); ok {
			_ = uc.CloseWrite()
		}
	}()
	go func() {
		defer copyWG.Done()
		_, _ = io.Copy(client, upstream)
		if cc, ok := client.(*net.UnixConn); ok {
			_ = cc.CloseWrite()
		}
	}()
	copyWG.Wait()
}

// Stop closes the relay listener, waits for active relays to terminate, and unlinks its unique relay socket.
func (r *sshAgentRelay) Stop() error {
	if r == nil {
		return nil
	}
	var stopErr error
	r.stopOnce.Do(func() {
		close(r.done)
		if err := r.listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			stopErr = errors.Join(stopErr, err)
		}
		r.wg.Wait()
		if r.runRoot != nil {
			if err := r.runRoot.Remove(r.sockName); err != nil && !errors.Is(err, os.ErrNotExist) {
				stopErr = errors.Join(stopErr, err)
			}
			if err := r.runRoot.Close(); err != nil {
				stopErr = errors.Join(stopErr, err)
			}
		}
	})
	return stopErr
}

// sessionSSHEnabled fails closed: SSH forwarding is enabled only when the
// session specification explicitly enabled it and the current profile allows it.
func sessionSSHEnabled(cfg *Config, session SessionSpec) bool {
	if cfg == nil || !session.SSH {
		return false
	}
	profile, err := resolveProfile(cfg, session.Profile)
	if err != nil {
		return false
	}
	if profile.SSHExplicit && !profile.SSH {
		return false
	}
	return true
}

func appendSSHAuthSockEnv(env []string, relaySock string) []string {
	if strings.TrimSpace(relaySock) == "" {
		return env
	}
	for _, entry := range env {
		if strings.HasPrefix(entry, "SSH_AUTH_SOCK=") {
			return env
		}
	}
	out := make([]string, 0, len(env)+1)
	out = append(out, env...)
	out = append(out, "SSH_AUTH_SOCK="+relaySock)
	return out
}

func appendExecSSHEnv(cfg *Config, rt containerRuntime, session SessionSpec, env []string, relaySock string) []string {
	rtName := ""
	if rt != nil {
		rtName = rt.Name()
	}
	return appendExecSSHEnvForOS(runtime.GOOS, rtName, sessionSSHEnabled(cfg, session), env, relaySock)
}

func appendExecSSHEnvForOS(goos string, rtName string, sshEnabled bool, env []string, relaySock string) []string {
	out := appendSSHAuthSockEnv(env, relaySock)
	if !isLinuxDockerSSHRelay(goos, rtName, sshEnabled) {
		return out
	}
	for _, entry := range out {
		if strings.HasPrefix(entry, "GIT_CONFIG_PARAMETERS=") {
			return out
		}
	}
	res := make([]string, 0, len(out)+1)
	res = append(res, out...)
	if strings.TrimSpace(relaySock) == "" {
		res = append(res, "GIT_CONFIG_PARAMETERS="+linuxUnsignedGitConfigParameters)
	} else {
		res = append(res, "GIT_CONFIG_PARAMETERS=")
	}
	return res
}

func (a *App) maybeStartSSHAgentRelay(cfg *Config, rt containerRuntime, session SessionSpec) (string, func()) {
	if runtime.GOOS != "linux" || rt == nil || rt.Name() != runtimeDocker {
		return "", func() {}
	}
	hostAuthSock := strings.TrimSpace(os.Getenv("SSH_AUTH_SOCK"))
	if hostAuthSock == "" {
		return "", func() {}
	}
	if !sessionSSHEnabled(cfg, session) {
		return "", func() {}
	}
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		return "", func() {}
	}
	runDir, err := sessionSSHRelayDir(stateRoot, session)
	if err != nil {
		a.verbosef("ssh agent relay unavailable for %s: %v", session.Name, err)
		return "", func() {}
	}
	relay, err := startSSHAgentRelay(runDir, hostAuthSock)
	if err != nil {
		a.verbosef("ssh agent relay unavailable for %s: %v", session.Name, err)
		return "", func() {}
	}
	return relay.containerSockPath, func() {
		_ = relay.Stop()
	}
}
