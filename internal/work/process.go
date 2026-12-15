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
)

const cancelledProcessDrainTimeout = 250 * time.Millisecond

type processOptions struct {
	Dir    string
	Env    []string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

func runProcessCapture(ctx context.Context, binary string, dir string, args ...string) (string, string, error) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	err := runProcess(ctx, binary, args, processOptions{
		Dir:    dir,
		Stdout: &stdout,
		Stderr: &stderr,
	})
	return strings.TrimSpace(stdout.String()), strings.TrimSpace(stderr.String()), err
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

	stdinFile, stdinWriter, closeStdin, err := setupProcessStdin(opts.Stdin)
	if err != nil {
		return err
	}
	defer func() { _ = closeStdin() }()

	stdoutFile, stdoutReader, closeStdoutChild, closeStdoutParent, err := setupProcessOutput(opts.Stdout)
	if err != nil {
		return err
	}
	defer func() { _ = closeStdoutParent() }()

	stderrFile, stderrReader, closeStderrChild, closeStderrParent, err := setupProcessOutput(opts.Stderr)
	if err != nil {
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
	childCloseErr := errors.Join(closeStdoutChild(), closeStderrChild())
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
			if copyErr != nil && !errors.Is(copyErr, syscall.EPIPE) {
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

	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = proc.Signal(syscall.SIGTERM)
		case <-done:
		}
	}()

	state, waitErr := proc.Wait()
	close(done)

	if ctxErr := ctx.Err(); ctxErr != nil {
		// On cancellation, bound I/O drain so inherited FDs held by background
		// helpers (such as OpenSSH ControlMaster mux processes) cannot block
		// client exit indefinitely.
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

func isTerminalReader(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) != 0
}
