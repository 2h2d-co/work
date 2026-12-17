package work

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const cancelledProcessDrainTimeout = 250 * time.Millisecond

var processKillGracePeriod = 500 * time.Millisecond

type processOptions struct {
	Dir    string
	Env    []string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

func runProcessCapture(ctx context.Context, binary string, args ...string) (string, string, error) {
	return runProcessCaptureWithEnv(ctx, binary, nil, args...)
}

func runProcessCaptureWithEnv(ctx context.Context, binary string, env []string, args ...string) (string, string, error) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	err := runProcess(ctx, binary, args, processOptions{
		Env:    env,
		Stdout: &stdout,
		Stderr: &stderr,
	})
	return strings.TrimSpace(stdout.String()), strings.TrimSpace(stderr.String()), err
}

// mergeChildProcessEnv overlays KEY=VALUE overrides on top of base,
// preserving existing order while replacing duplicate keys.
func mergeChildProcessEnv(base []string, extra []string) []string {
	if len(extra) == 0 {
		return base
	}
	out := make([]string, 0, len(base)+len(extra))
	indexByKey := make(map[string]int, len(base)+len(extra))
	addEntry := func(entry string) {
		key, _, hasEq := strings.Cut(entry, "=")
		if !hasEq || key == "" {
			return
		}
		if idx, exists := indexByKey[key]; exists {
			out[idx] = entry
			return
		}
		indexByKey[key] = len(out)
		out = append(out, entry)
	}
	for _, entry := range base {
		addEntry(entry)
	}
	for _, entry := range extra {
		addEntry(entry)
	}
	return out
}

func runProcess(ctx context.Context, binary string, args []string, opts processOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	binPath, err := exec.LookPath(binary)
	if err != nil {
		return err
	}

	stdinFile, stdinWriter, closeStdinChild, err := setupProcessStdin(opts.Stdin)
	if err != nil {
		return err
	}

	stdoutFile, stdoutReader, closeStdoutChild, closeStdoutParent, err := setupProcessOutput(opts.Stdout)
	if err != nil {
		_ = closeStdinChild()
		if stdinWriter != nil {
			_ = stdinWriter.Close()
		}
		return err
	}
	defer func() { _ = closeStdoutParent() }()

	stderrFile, stderrReader, closeStderrChild, closeStderrParent, err := setupProcessOutput(opts.Stderr)
	if err != nil {
		_ = closeStdinChild()
		if stdinWriter != nil {
			_ = stdinWriter.Close()
		}
		_ = closeStdoutChild()
		return err
	}
	defer func() { _ = closeStderrParent() }()

	env := opts.Env
	if len(env) == 0 {
		env = os.Environ()
	}
	argv := make([]string, 0, len(args)+1)
	argv = append(argv, binary)
	argv = append(argv, args...)

	proc, err := os.StartProcess(binPath, argv, &os.ProcAttr{
		Dir:   opts.Dir,
		Env:   env,
		Files: []*os.File{stdinFile, stdoutFile, stderrFile},
	})
	// Immediately close all child-side pipe ends in the parent so EOF and EPIPE
	// propagate cleanly when the child exits without draining stdin.
	childCloseErr := errors.Join(closeStdinChild(), closeStdoutChild(), closeStderrChild())
	if err != nil {
		if stdinWriter != nil {
			_ = stdinWriter.Close()
		}
		return errors.Join(err, childCloseErr)
	}
	if childCloseErr != nil {
		_ = proc.Kill()
		_, _ = proc.Wait()
		if stdinWriter != nil {
			_ = stdinWriter.Close()
		}
		return childCloseErr
	}

	var wg sync.WaitGroup
	var ioErrMu sync.Mutex
	var ioErr error
	recordIOErr := func(e error) {
		if e == nil {
			return
		}
		ioErrMu.Lock()
		ioErr = errors.Join(ioErr, e)
		ioErrMu.Unlock()
	}

	if stdinWriter != nil && opts.Stdin != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, copyErr := io.Copy(stdinWriter, opts.Stdin)
			closeErr := stdinWriter.Close()
			if copyErr != nil && !errors.Is(copyErr, syscall.EPIPE) && !errors.Is(copyErr, os.ErrClosed) {
				recordIOErr(copyErr)
			}
			if closeErr != nil && !errors.Is(closeErr, os.ErrClosed) {
				recordIOErr(closeErr)
			}
		}()
	}

	if stdoutReader != nil && opts.Stdout != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, copyErr := io.Copy(opts.Stdout, stdoutReader)
			recordIOErr(copyErr)
		}()
	}

	if stderrReader != nil && opts.Stderr != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, copyErr := io.Copy(opts.Stderr, stderrReader)
			recordIOErr(copyErr)
		}()
	}

	grace := processKillGracePeriod
	if grace <= 0 {
		grace = 500 * time.Millisecond
	}
	done := make(chan struct{})
	cancelDone := make(chan struct{})
	go func() {
		defer close(cancelDone)
		select {
		case <-ctx.Done():
			_ = proc.Signal(syscall.SIGTERM)
			timer := time.NewTimer(grace)
			defer timer.Stop()
			select {
			case <-done:
			case <-timer.C:
				_ = proc.Signal(syscall.SIGKILL)
			}
		case <-done:
		}
	}()

	state, waitErr := proc.Wait()
	close(done)
	<-cancelDone

	if ctxErr := ctx.Err(); ctxErr != nil {
		drained := make(chan struct{})
		go func() {
			wg.Wait()
			close(drained)
		}()
		timer := time.NewTimer(cancelledProcessDrainTimeout)
		select {
		case <-drained:
			timer.Stop()
		case <-timer.C:
			if stdoutReader != nil {
				_ = stdoutReader.SetReadDeadline(time.Now())
				_ = stdoutReader.Close()
			}
			if stderrReader != nil {
				_ = stderrReader.SetReadDeadline(time.Now())
				_ = stderrReader.Close()
			}
			if stdinWriter != nil {
				_ = stdinWriter.Close()
			}
			<-drained
		}
		return ctxErr
	}

	wg.Wait()

	if err := errors.Join(waitErr, ioErr); err != nil {
		return err
	}
	if !state.Success() {
		code := state.ExitCode()
		if code <= 0 {
			code = 1
		}
		return ExitError{
			Code: code,
			Err:  fmt.Errorf("%s exited with %s", binary, state.String()),
		}
	}
	return nil
}

func setupProcessStdin(r io.Reader) (*os.File, *os.File, func() error, error) {
	if r == nil {
		devNull, err := os.Open(os.DevNull)
		if err != nil {
			return nil, nil, nil, err
		}
		return devNull, nil, devNull.Close, nil
	}
	if f, ok := r.(*os.File); ok {
		return f, nil, func() error { return nil }, nil
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, nil, nil, err
	}
	return pr, pw, pr.Close, nil
}

func setupProcessOutput(w io.Writer) (*os.File, *os.File, func() error, func() error, error) {
	if w == nil {
		devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		return devNull, nil, devNull.Close, func() error { return nil }, nil
	}
	if f, ok := w.(*os.File); ok {
		return f, nil, func() error { return nil }, func() error { return nil }, nil
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, nil, nil, nil, err
	}
	return pw, pr, pw.Close, pr.Close, nil
}

func isTerminalFile(f *os.File) bool {
	if f == nil {
		return false
	}
	_, err := unix.IoctlGetWinsize(int(f.Fd()), unix.TIOCGWINSZ)
	return err == nil
}

func isTerminalReader(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	return isTerminalFile(f)
}

func isTerminalWriter(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	return isTerminalFile(f)
}
