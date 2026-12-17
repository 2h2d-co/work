package work

import (
	"bytes"
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRunProcessNoStdinPipeDeadlock(t *testing.T) {
	// Pass 4 MiB of stdin to a process that exits immediately without reading it.
	// Without closing the child read-end of the stdin pipe in the parent after
	// os.StartProcess, io.Copy blocks forever on the full kernel pipe buffer.
	bigInput := bytes.NewReader(bytes.Repeat([]byte("A"), 4*1024*1024))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	start := time.Now()
	err := runProcess(ctx, "/bin/sh", []string{"-c", "exit 0"}, processOptions{
		Stdin: bigInput,
	})
	if err != nil {
		t.Fatalf("runProcess returned unexpected error: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("runProcess took too long (%v); possible stdin pipe deadlock", elapsed)
	}
}

func TestRunProcessEscalatesToSIGKILL(t *testing.T) {
	prevGrace := processKillGracePeriod
	processKillGracePeriod = 150 * time.Millisecond
	t.Cleanup(func() { processKillGracePeriod = prevGrace })

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := runProcess(ctx, "/bin/sh", []string{"-c", `trap "" TERM; while true; do sleep 1; done`}, processOptions{})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("SIGKILL escalation took too long (%v)", elapsed)
	}
}

func TestIsTerminalReaderRejectsDevNullAndPipe(t *testing.T) {
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatalf("open /dev/null: %v", err)
	}
	defer func() { _ = devNull.Close() }()
	if isTerminalReader(devNull) {
		t.Errorf("isTerminalReader(/dev/null) = true, want false")
	}

	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer func() {
		_ = pr.Close()
		_ = pw.Close()
	}()
	if isTerminalReader(pr) {
		t.Errorf("isTerminalReader(pipe) = true, want false")
	}
	if isTerminalWriter(pw) {
		t.Errorf("isTerminalWriter(pipe) = true, want false")
	}

	devNullW, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open /dev/null for write: %v", err)
	}
	defer func() { _ = devNullW.Close() }()
	if isTerminalWriter(devNullW) {
		t.Errorf("isTerminalWriter(/dev/null) = true, want false")
	}
	if isTerminalWriter(&bytes.Buffer{}) {
		t.Errorf("isTerminalWriter(bytes.Buffer) = true, want false")
	}
}

func TestRuntimePassesEnvKeysOnlyOnCLIArgv(t *testing.T) {
	secretVal := "super-secret-api-key-999"
	spec := containerStartSpec{
		Name:  "work-test",
		Image: "work-base:debian13-mise",
		Env:   []string{"MY_TOKEN=" + secretVal, "HOME=/home/work"},
	}

	dArgs, dEnv := dockerRunArgs(spec, "linux")
	aArgs, aEnv := appleRunArgs(spec)
	eArgs, eEnv := commonExecArgs(containerExecSpec{
		ContainerName: "work-test",
		Env:           []string{"MY_TOKEN=" + secretVal},
		Command:       []string{"env"},
	})

	for name, args := range map[string][]string{
		"dockerRunArgs":  dArgs,
		"appleRunArgs":   aArgs,
		"dockerExecArgs": eArgs,
	} {
		joined := strings.Join(args, " ")
		if strings.Contains(joined, secretVal) {
			t.Errorf("%s leaked secret value onto CLI argv: %v", name, args)
		}
		if !slices.Contains(args, "MY_TOKEN") {
			t.Errorf("%s missing -e MY_TOKEN name-only flag: %v", name, args)
		}
	}
	for name, env := range map[string][]string{
		"dockerRunEnv":  dEnv,
		"appleRunEnv":   aEnv,
		"dockerExecEnv": eEnv,
	} {
		if !slices.Contains(env, "MY_TOKEN="+secretVal) {
			t.Errorf("%s missing MY_TOKEN in child process env: %v", name, env)
		}
	}
}
