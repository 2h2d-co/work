package work

import (
	"slices"
	"testing"
)

func TestDockerRunArgsMacOSAndLinux(t *testing.T) {
	spec := containerStartSpec{
		Name:         "work-test-1",
		Image:        "debian:13-slim",
		Workdir:      "/dev/myrepo",
		Home:         "/home/work",
		ReadOnlyRoot: true,
		SSH:          true,
		CPUs:         4,
		Memory:       "8G",
		Tmpfs:        []string{"/tmp", "/var/tmp"},
		Mounts: []mountSpec{
			{Source: "/host/ws", Target: "/dev/myrepo"},
			{Source: "/host/.gitconfig", Target: "/home/work/.gitconfig", ReadOnly: true},
		},
		Env:     []string{"HOME=/home/work", "XDG_CACHE_HOME=/cache"},
		Command: []string{"sleep", "infinity"},
	}

	macArgs := dockerRunArgs(spec, "darwin", "/ignored/on/darwin.sock")
	wantMac := []string{
		"run", "-d", "--init", "--name", "work-test-1",
		"--security-opt", "no-new-privileges",
		"--cap-drop=ALL",
		"--pids-limit", "4096",
		"--read-only",
		"--tmpfs", "/tmp",
		"--tmpfs", "/var/tmp",
		"--cpus", "4",
		"--memory", "8G",
		"-w", "/dev/myrepo",
		"-v", "/host/ws:/dev/myrepo",
		"-v", "/host/.gitconfig:/home/work/.gitconfig:ro",
		"-v", dockerHostSSHAuthSock + ":" + dockerHostSSHAuthSock,
		"-e", "SSH_AUTH_SOCK=" + dockerHostSSHAuthSock,
		"-e", "HOME=/home/work",
		"-e", "XDG_CACHE_HOME=/cache",
		"debian:13-slim",
		"sleep", "infinity",
	}
	if !slices.Equal(macArgs, wantMac) {
		t.Fatalf("dockerRunArgs(darwin) =\n%#v\nwant\n%#v", macArgs, wantMac)
	}

	linuxArgs := dockerRunArgs(spec, "linux", "/run/user/1000/ssh.sock")
	if !slices.Contains(linuxArgs, "/run/user/1000/ssh.sock:"+dockerHostSSHAuthSock) {
		t.Fatalf("linux docker args missing host SSH_AUTH_SOCK mount: %#v", linuxArgs)
	}
}

func TestDockerExecArgs(t *testing.T) {
	args := dockerExecArgs(containerExecSpec{
		ContainerName: "work-1",
		Workdir:       "/dev/repo",
		Env:           []string{"FOO=bar"},
		Command:       []string{"git", "status"},
		Interactive:   true,
		TTY:           true,
	})
	want := []string{"exec", "-i", "-t", "-w", "/dev/repo", "-e", "FOO=bar", "work-1", "git", "status"}
	if !slices.Equal(args, want) {
		t.Fatalf("dockerExecArgs() = %#v, want %#v", args, want)
	}
}

func TestAppleRunAndExecArgs(t *testing.T) {
	spec := containerStartSpec{
		Name:         "work-apple-1",
		Image:        "debian:13-slim",
		Workdir:      "/dev/2h2d-co",
		Home:         "/home/work",
		ReadOnlyRoot: true,
		SSH:          true,
		CPUs:         2,
		Memory:       "4G",
		Tmpfs:        []string{"/tmp"},
		Mounts: []mountSpec{
			{Source: "/host/ws", Target: "/dev/2h2d-co"},
			{Source: "/host/.config/git", Target: "/home/work/.config/git", ReadOnly: true},
		},
		Env:     []string{"HOME=/home/work"},
		Command: []string{"sleep", "infinity"},
	}

	runArgs := appleRunArgs(spec)
	wantRun := []string{
		"run", "-d", "--init", "--name", "work-apple-1",
		"--read-only",
		"--tmpfs", "/tmp",
		"--ssh",
		"--cpus", "2",
		"--memory", "4G",
		"-w", "/dev/2h2d-co",
		"-v", "/host/ws:/dev/2h2d-co",
		"-v", "/host/.config/git:/home/work/.config/git:ro",
		"-e", "HOME=/home/work",
		"debian:13-slim",
		"sleep", "infinity",
	}
	if !slices.Equal(runArgs, wantRun) {
		t.Fatalf("appleRunArgs() =\n%#v\nwant\n%#v", runArgs, wantRun)
	}

	execArgs := appleExecArgs(containerExecSpec{
		ContainerName: "work-apple-1",
		Workdir:       "/dev/2h2d-co",
		Command:       []string{"/bin/bash", "-l"},
		Interactive:   true,
		TTY:           false,
	})
	wantExec := []string{"exec", "-i", "-w", "/dev/2h2d-co", "work-apple-1", "/bin/bash", "-l"}
	if !slices.Equal(execArgs, wantExec) {
		t.Fatalf("appleExecArgs() = %#v, want %#v", execArgs, wantExec)
	}
}

func TestParseAppleInspectState(t *testing.T) {
	if got := parseAppleInspectState(`[{"status":"running"}]`); got != containerStateRunning {
		t.Fatalf("got %q, want running", got)
	}
	if got := parseAppleInspectState(`[{"status":"stopped"}]`); got != containerStateStopped {
		t.Fatalf("got %q, want stopped", got)
	}
	if got := parseAppleInspectState(`[]`); got != containerStateMissing {
		t.Fatalf("got %q, want missing", got)
	}
}

func TestAutoRuntimeOrder(t *testing.T) {
	if got := autoRuntimeOrder("linux"); !slices.Equal(got, []string{runtimeDocker}) {
		t.Fatalf("linux order = %#v", got)
	}
	if got := autoRuntimeOrder("darwin"); !slices.Equal(got, []string{runtimeDocker, runtimeApple}) {
		t.Fatalf("darwin order = %#v", got)
	}
}
