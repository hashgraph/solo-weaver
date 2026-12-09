// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package ui

import (
	"errors"
	"io"
	"os"
	"sync"

	"github.com/automa-saga/logx"
	"github.com/joomcode/errorx"
	"golang.org/x/sys/unix"
)

// dup2 is replaced in tests to make a redirect or restore fail.
var dup2 = unix.Dup2

// CaptureOutput redirects file descriptors 1 (stdout) and 2 (stderr) to
// discard pipes at the OS level using dup2. This catches ALL output — even
// from third-party C/Go libraries that captured the fd at init time or write
// directly to fd 1/2 (e.g. Helm OCI "Pulled:", syspkg "apt manager").
//
// os.Stdout and os.Stderr are never replaced: they already write to fd 1 and
// 2, so they follow the redirect. A replaced *os.File would be garbage, and
// its finalizer would close fd 1 or 2 under the live object.
//
// Returns an *os.File backed by a copy of the original stdout (for the output
// handler to write to) and a cleanup function that restores both fds. Cleanup
// runs once; later calls do nothing. If the capture cannot be set up, fd 1 and
// 2 are put back and it returns os.Stdout with a no-op cleanup. If they cannot
// be put back, it returns as if the capture worked, so the caller still draws
// on the terminal and cleanup tries the restore again.
func CaptureOutput() (origStdout *os.File, cleanup func()) {
	noCapture := func(err error) (*os.File, func()) {
		logx.As().Warn().Err(err).Msg("Could not capture stdout/stderr; running without output capture")
		return os.Stdout, func() {}
	}

	origStdoutFd, err := unix.Dup(1)
	if err != nil {
		return noCapture(errorx.ExternalError.Wrap(err, "duplicate fd 1"))
	}
	origStderrFd, err := unix.Dup(2)
	if err != nil {
		_ = unix.Close(origStdoutFd)
		return noCapture(errorx.ExternalError.Wrap(err, "duplicate fd 2"))
	}

	r, w, err := os.Pipe()
	if err != nil {
		_ = unix.Close(origStdoutFd)
		_ = unix.Close(origStderrFd)
		return noCapture(errorx.ExternalError.Wrap(err, "create capture pipe"))
	}
	// Drain before redirecting: if a restore fails, fd 1 or 2 stays on the
	// pipe, and a write to a pipe with no reader kills the process (SIGPIPE).
	go func() { _, _ = io.Copy(io.Discard, r) }()

	// w.Fd() also puts the pipe in blocking mode, which writers on fd 1/2 expect.
	if err := redirectStdio(int(w.Fd())); err != nil {
		restoreErr := restoreStdio(origStdoutFd, origStderrFd)
		if restoreErr == nil {
			_ = w.Close()
			_ = r.Close()
			_ = unix.Close(origStdoutFd)
			_ = unix.Close(origStderrFd)
			return noCapture(err)
		}
		logx.As().Error().Err(errors.Join(err, restoreErr)).
			Msg("Could not redirect stdout/stderr, nor put them back; cleanup will retry")
	}

	origStdout = os.NewFile(uintptr(origStdoutFd), "/dev/stdout")
	var once sync.Once
	return origStdout, func() {
		once.Do(func() {
			if err := restoreStdio(origStdoutFd, origStderrFd); err != nil {
				// fd 1 or 2 stays on the pipe. The drain goroutine keeps the
				// reader open; GC may close w and the saved fds later, which
				// does not affect fd 1 or 2.
				reportRestoreFailure(origStderrFd, err)
				return
			}
			_ = w.Close()
			_ = r.Close()
			_ = origStdout.Close() // owns origStdoutFd
			_ = unix.Close(origStderrFd)
		})
	}
}

// redirectStdio points fd 1 and 2 at fd. On failure fd 1 may already be moved;
// the caller restores both.
func redirectStdio(fd int) error {
	if err := dup2(fd, 1); err != nil {
		return errorx.ExternalError.Wrap(err, "redirect fd 1")
	}
	if err := dup2(fd, 2); err != nil {
		return errorx.ExternalError.Wrap(err, "redirect fd 2")
	}
	return nil
}

// restoreStdio points fd 1 and 2 back at the saved copies. It tries both even
// if the first fails.
func restoreStdio(origStdoutFd, origStderrFd int) error {
	var errs []error
	if err := dup2(origStdoutFd, 1); err != nil {
		errs = append(errs, errorx.ExternalError.Wrap(err, "restore fd 1"))
	}
	if err := dup2(origStderrFd, 2); err != nil {
		errs = append(errs, errorx.ExternalError.Wrap(err, "restore fd 2"))
	}
	return errors.Join(errs...)
}

// reportRestoreFailure tells the operator that terminal output stopped. The
// log alone is not enough: console logging is off during a TUI run, and fd 2
// may be on the pipe, so the notice goes to the saved stderr.
func reportRestoreFailure(origStderrFd int, err error) {
	logx.As().Error().Err(err).Msg("Could not restore stdout/stderr after output capture; terminal output stays discarded")
	_, _ = unix.Write(origStderrFd, []byte("Terminal output stopped: could not restore stdout/stderr. See the log file.\n"))
}
