package work

import (
	"context"
	"crypto/rand"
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
)

const (
	containerSSHRelayDir             = "/run/work-ssh"
	maxSSHRelaySocketPathLen         = 100
	sampleSSHRelaySocketName         = "agent-12345678.sock"
	linuxUnsignedGitConfigParameters = "'commit.gpgsign=false' 'tag.gpgsign=false'"

	defaultImageUID = 1000
	defaultImageGID = 1000
)

func sessionSSHRelayShortID(sessionID string) string {
	compact := strings.ReplaceAll(strings.TrimSpace(sessionID), "-", "")
	if len(compact) > 12 {
		compact = compact[:12]
	}
	if compact == "" {
		return "session"
	}
	return compact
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

func sessionSSHRelayDir(stateRoot string, session sessionRecord) string {
	return sessionSSHRelayDirWithTemp(stateRoot, session, string(filepath.Separator)+"tmp", os.Getuid())
}

func sessionSSHRelayDirWithTemp(stateRoot string, session sessionRecord, tempDir string, uid int) string {
	shortID := sessionSSHRelayShortID(session.ID)
	if strings.TrimSpace(stateRoot) != "" {
		dir := filepath.Join(stateRoot, "run", shortID)
		if len(filepath.Join(dir, sampleSSHRelaySocketName)) < maxSSHRelaySocketPathLen {
			return dir
		}
	}
	uidDir := fmt.Sprintf("work-ssh-%d", uid)
	fallback := filepath.Join(tempDir, uidDir, shortID)
	if len(filepath.Join(fallback, sampleSSHRelaySocketName)) < maxSSHRelaySocketPathLen {
		return fallback
	}
	return filepath.Join(string(filepath.Separator)+"tmp", uidDir, shortID)
}

func cleanupSessionSSHRelayDir(stateRoot string, session sessionRecord) {
	if strings.TrimSpace(session.ID) == "" {
		return
	}
	_ = os.RemoveAll(sessionSSHRelayDir(stateRoot, session))
}

func isLinuxDockerSSHRelay(goos string, rtName string, sshEnabled bool) bool {
	return goos == "linux" && rtName == runtimeDocker && sshEnabled
}

// prepareLinuxSSHRelayDir creates a short private relay directory (0700) on
// Linux Docker when SSH agent forwarding is enabled so containers mount a
// stable directory at /run/work-ssh whose Unix socket paths stay well within
// Linux's 107-byte sockaddr_un.sun_path limit.
func prepareLinuxSSHRelayDir(goos string, rtName string, sshEnabled bool, stateRoot string, session sessionRecord) (string, error) {
	if !isLinuxDockerSSHRelay(goos, rtName, sshEnabled) || strings.TrimSpace(session.ID) == "" {
		return "", nil
	}
	runDir := sessionSSHRelayDir(stateRoot, session)
	runRoot, err := openPrivateSSHRelayRoot(runDir, "session ssh relay directory")
	if err != nil {
		return "", err
	}
	_ = runRoot.Close()
	return runDir, nil
}

// prepareLinuxIdentityMounts generates minimal <sessionDir>/etc/passwd and
// <sessionDir>/etc/group files and returns read-only mounts to /etc/passwd and
// /etc/group when running Linux Docker with a host UID or GID different from 1000.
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

func renderLinuxPasswd(uid int, gid int, containerHome string, shell string) (string, error) {
	if err := validateContainerHomePath("container.home", containerHome); err != nil {
		return "", err
	}
	if err := validateContainerShell("container.shell", shell, false); err != nil {
		return "", err
	}
	cleanHome := path.Clean(strings.TrimSpace(containerHome))
	type passwdEntry struct {
		uid  int
		line string
	}
	defaults := []passwdEntry{
		{uid: 0, line: "root:x:0:0:root:/root:/bin/bash"},
		{uid: 1, line: "daemon:x:1:1:daemon:/usr/sbin:/usr/sbin/nologin"},
		{uid: 2, line: "bin:x:2:2:bin:/bin:/usr/sbin/nologin"},
		{uid: 3, line: "sys:x:3:3:sys:/dev:/usr/sbin/nologin"},
		{uid: 65534, line: "nobody:x:65534:65534:nobody:/nonexistent:/usr/sbin/nologin"},
	}
	var b strings.Builder
	for _, entry := range defaults {
		if entry.uid == uid {
			continue
		}
		b.WriteString(entry.line)
		b.WriteByte('\n')
	}
	_, _ = fmt.Fprintf(&b, "work:x:%d:%d::%s:%s\n", uid, gid, cleanHome, shell)
	return b.String(), nil
}

func renderLinuxGroup(gid int) string {
	type groupEntry struct {
		gid  int
		line string
	}
	defaults := []groupEntry{
		{gid: 0, line: "root:x:0:"},
		{gid: 1, line: "daemon:x:1:"},
		{gid: 2, line: "bin:x:2:"},
		{gid: 3, line: "sys:x:3:"},
		{gid: 65534, line: "nogroup:x:65534:"},
	}
	var b strings.Builder
	for _, entry := range defaults {
		if entry.gid == gid {
			continue
		}
		b.WriteString(entry.line)
		b.WriteByte('\n')
	}
	_, _ = fmt.Fprintf(&b, "work:x:%d:\n", gid)
	return b.String()
}

type sshAgentRelay struct {
	sockPath          string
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
	return "agent-" + hex.EncodeToString(b[:]) + ".sock", nil
}

// startSSHAgentRelay listens on a unique <sessionRunDir>/agent-<8hex>.sock
// socket (0600) and bidirectionally relays each accepted connection to
// hostAuthSock so overlapping exec calls cannot unlink each other's sockets.
func startSSHAgentRelay(sessionRunDir string, hostAuthSock string) (*sshAgentRelay, error) {
	runDir := strings.TrimSpace(sessionRunDir)
	upstream := strings.TrimSpace(hostAuthSock)
	if runDir == "" {
		return nil, errors.New("ssh relay run directory is required")
	}
	if upstream == "" {
		return nil, errors.New("host SSH_AUTH_SOCK path is required")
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
		sockPath:          sockPath,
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
		} else if err := os.Remove(r.sockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			stopErr = errors.Join(stopErr, err)
		}
	})
	return stopErr
}

func sessionSSHEnabled(cfg *Config, session sessionRecord) bool {
	if cfg == nil {
		return false
	}
	var projectCfg ProjectConfig
	if strings.TrimSpace(session.SourcePath) != "" {
		if loaded, _, ok, err := loadProjectConfigForSessionWithRaw(context.Background(), session); err == nil && ok {
			projectCfg = loaded
		}
	}
	profile, err := resolveProfile(cfg, session.Profile)
	if err != nil {
		profile, _ = builtinProfileBase(profileTrusted)
	}
	return resolveEffectiveSSH(cfg, projectCfg, profile)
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

func appendExecSSHEnv(cfg *Config, rt containerRuntime, session sessionRecord, env []string, relaySock string) []string {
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

func (a *App) maybeStartSSHAgentRelay(cfg *Config, rt containerRuntime, session sessionRecord) (string, func()) {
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
	runDir := sessionSSHRelayDir(stateRoot, session)
	relay, err := startSSHAgentRelay(runDir, hostAuthSock)
	if err != nil {
		a.verbosef("ssh agent relay unavailable for %s: %v", session.ID, err)
		return "", func() {}
	}
	return relay.containerSockPath, func() {
		_ = relay.Stop()
	}
}
