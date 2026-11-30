// SPDX-License-Identifier: Apache-2.0

package os

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/automa-saga/errx"
	"github.com/coreos/go-systemd/v22/dbus"
	godbus "github.com/godbus/dbus/v5"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/joomcode/errorx"
)

// jobTimeout bounds every call to systemd: connecting, each request, and the
// wait for a job's result. A caller's shorter deadline still wins. Three minutes
// is systemd's default 90s stop plus 90s start; a unit whose start systemd does
// not bound (TimeoutStartSec=0, or Type=oneshot without TimeoutStartSec) can
// still run past it.
var jobTimeout = 3 * time.Minute

// DaemonReload reloads the systemd manager configuration.
// It is equivalent to running "systemctl daemon-reload".
// It gives up after jobTimeout, or the caller's deadline if shorter.
func DaemonReload(ctx context.Context) (err error) {
	ctx, cancel := context.WithTimeout(ctx, jobTimeout)
	defer cancel()
	defer func() { err = timedOut(ctx, err, "reload its unit files") }()

	conn, err := dbus.NewSystemConnectionContext(ctx)
	if err != nil {
		return ErrSystemdConnection.Wrap(err, "failed to connect to systemd")
	}
	defer conn.Close()

	if err := conn.ReloadContext(ctx); err != nil {
		return ErrSystemdOperation.Wrap(err, "daemon-reload failed")
	}
	return nil
}

// EnableService enables the specified service.
// It is equivalent to running "systemctl enable <service>".
// The service name can be provided with or without the .service suffix.
// It gives up after jobTimeout, or the caller's deadline if shorter.
func EnableService(ctx context.Context, name string) (err error) {
	// Ensure the service name has the .service suffix
	serviceName := ensureServiceSuffix(name)

	ctx, cancel := context.WithTimeout(ctx, jobTimeout)
	defer cancel()
	defer func() { err = timedOut(ctx, err, "enable "+serviceName) }()

	conn, err := dbus.NewSystemConnectionContext(ctx)
	if err != nil {
		return ErrSystemdConnection.Wrap(err, "failed to connect to systemd")
	}
	defer conn.Close()

	// The second parameter 'false' means not to enable for runtime only, but rather persistently.
	// The third parameter 'true' means to force overwrite existing symlinks.
	_, _, err = conn.EnableUnitFilesContext(ctx, []string{serviceName}, false, true)
	if err != nil {
		return ErrSystemdOperation.Wrap(err, "failed to enable service %s", serviceName).
			WithProperty(errorx.RegisterProperty("service"), serviceName)
	}

	return nil
}

// DisableService disables the specified service.
// It is equivalent to running "systemctl disable <service>".
// The service name can be provided with or without the .service suffix.
// It gives up after jobTimeout, or the caller's deadline if shorter.
func DisableService(ctx context.Context, name string) (err error) {
	// Ensure the service name has the .service suffix
	serviceName := ensureServiceSuffix(name)

	ctx, cancel := context.WithTimeout(ctx, jobTimeout)
	defer cancel()
	defer func() { err = timedOut(ctx, err, "disable "+serviceName) }()

	conn, err := dbus.NewSystemConnectionContext(ctx)
	if err != nil {
		return ErrSystemdConnection.Wrap(err, "failed to connect to systemd")
	}
	defer conn.Close()

	// The second parameter 'false' means not to disable for runtime only, but rather persistently.
	_, err = conn.DisableUnitFilesContext(ctx, []string{serviceName}, false)
	if err != nil {
		return ErrSystemdOperation.Wrap(err, "failed to disable service %s", serviceName).
			WithProperty(errorx.RegisterProperty("service"), serviceName)
	}

	return nil
}

// IsServiceEnabled checks if the specified service is enabled.
// The service name can be provided with or without the .service suffix.
// It gives up after jobTimeout, or the caller's deadline if shorter.
func IsServiceEnabled(ctx context.Context, name string) (enabled bool, err error) {
	// Ensure the service name has the .service suffix
	serviceName := ensureServiceSuffix(name)

	ctx, cancel := context.WithTimeout(ctx, jobTimeout)
	defer cancel()
	defer func() { err = timedOut(ctx, err, "report whether "+serviceName+" is enabled") }()

	conn, err := dbus.NewSystemConnectionContext(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()

	// List unit files matching this name
	unitFiles, err := conn.ListUnitFilesByPatternsContext(ctx, []string{}, []string{serviceName})
	if err != nil {
		return false, err
	}

	if len(unitFiles) == 0 {
		return false, nil
	}

	// Check if the unit file is in enabled state
	return unitFiles[0].Type == "enabled", nil
}

// StartService starts the specified service if it is not already running.
// If the service is already active, systemd returns immediately without
// interrupting it (no-op on a running unit). This is equivalent to
// running "systemctl start <service>".
// The service name can be provided with or without the .service suffix.
// It gives up after jobTimeout, or the caller's deadline if shorter, and leaves
// the job queued; systemd may still finish it.
func StartService(ctx context.Context, name string) error {
	return runJob(ctx, name, "start", (*dbus.Conn).StartUnitContext)
}

// RestartService restarts the specified service, stopping it first if running.
// This function waits until the service is fully started.
// It is equivalent to running "systemctl restart <service>".
// The service name can be provided with or without the .service suffix.
// It gives up after jobTimeout, or the caller's deadline if shorter, and leaves
// the job queued; systemd may still finish it.
func RestartService(ctx context.Context, name string) error {
	return runJob(ctx, name, "restart", (*dbus.Conn).RestartUnitContext)
}

// systemdErrorPrefix starts the name of every error systemd itself replies
// with; errors from the bus carry org.freedesktop.DBus.Error names instead.
const systemdErrorPrefix = "org.freedesktop.systemd1."

// IsRequestRejected reports whether systemd refused the request itself, for
// example a unit it could not load or one that refuses manual starts. systemd
// refuses before it queues a job, so a rejected start or stop left none behind.
// A timeout or a failed job is not a rejection.
func IsRequestRejected(err error) bool {
	for err != nil {
		var dbusErr godbus.Error
		if errors.As(err, &dbusErr) {
			return strings.HasPrefix(dbusErr.Name, systemdErrorPrefix)
		}
		if ex := errorx.Cast(err); ex != nil {
			err = ex.Cause()
			continue
		}
		err = errors.Unwrap(err)
	}
	return false
}

// StopService stops the specified service.
// This function waits until the service is fully stopped.
// It is equivalent to running "systemctl stop <service>".
// The service name can be provided with or without the .service suffix.
// It gives up after jobTimeout, or the caller's deadline if shorter, and leaves
// the job queued; systemd may still finish it.
func StopService(ctx context.Context, name string) error {
	return runJob(ctx, name, "stop", (*dbus.Conn).StopUnitContext)
}

// submitJob queues a unit job and returns its ID; the job's result is sent on ch.
type submitJob func(c *dbus.Conn, ctx context.Context, unit, mode string, ch chan<- string) (int, error)

// runJob queues a job for the named unit and waits for its result.
func runJob(ctx context.Context, name, verb string, submit submitJob) (err error) {
	// Ensure the service name has the .service suffix
	serviceName := ensureServiceSuffix(name)

	ctx, cancel := context.WithTimeout(ctx, jobTimeout)
	defer cancel()
	defer func() { err = onDeadline(ctx, err, verb, serviceName) }()

	conn, err := dbus.NewSystemConnectionContext(ctx)
	if err != nil {
		return ErrSystemdConnection.Wrap(err, "failed to connect to systemd")
	}
	defer conn.Close()

	jobChan := make(chan string, 1) // buffered channel to avoid goroutine leaks

	// 'replace' replaces any job already queued for the unit.
	jobID, err := submit(conn, ctx, serviceName, "replace", jobChan)
	if err != nil {
		return ErrSystemdOperation.Wrap(err, "failed to %s service %s", verb, serviceName).
			WithProperty(errorx.RegisterProperty("service"), serviceName)
	}

	return awaitJob(ctx, jobChan, jobID, verb, serviceName)
}

// awaitJob waits for systemd to report the result of a queued job. If ctx ends
// first, the job is left queued and systemd may still finish it.
func awaitJob(ctx context.Context, jobChan <-chan string, jobID int, verb, serviceName string) error {
	select {
	case result := <-jobChan:
		if result != "done" {
			return ErrSystemdOperation.New("service %s %s failed: %s", serviceName, verb, result).
				WithProperty(errorx.RegisterProperty("service"), serviceName).
				WithProperty(errorx.RegisterProperty("job_result"), result)
		}
		return nil

	case <-ctx.Done():
		return ErrSystemdOperation.Wrap(ctx.Err(), "stopped waiting for job %d", jobID).
			WithProperty(errorx.RegisterProperty("service"), serviceName)
	}
}

// hitDeadline reports whether err ended a call because ctx's deadline passed.
// A caller's cancel is not a deadline.
func hitDeadline(ctx context.Context, err error) bool {
	return err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)
}

// timedOut turns an error caused by ctx's deadline into a timeout that says what
// systemd was asked to do. Any other error is returned as is.
func timedOut(ctx context.Context, err error, op string) error {
	if !hitDeadline(ctx, err) {
		return err
	}
	return ErrSystemdOperation.Wrap(err, "timed out waiting for systemd to %s", op)
}

// onDeadline is timedOut for a unit job, and also tells the operator what to run.
func onDeadline(ctx context.Context, err error, verb, serviceName string) error {
	if !hitDeadline(ctx, err) {
		return err
	}
	return errx.Decorate(
		timedOut(ctx, err, verb+" "+serviceName),
		reasons.ServiceOperationFailed,
		"Check for a job still queued: sudo systemctl list-jobs",
		fmt.Sprintf("Once list-jobs shows no job for %s: sudo systemctl %s %s", serviceName, verb, serviceName),
		fmt.Sprintf("Check the unit's logs: sudo journalctl -u %s -n 50 --no-pager", serviceName),
	)
}

// IsServiceRunning checks if the specified service is running.
// The service name can be provided with or without the .service suffix.
// It gives up after jobTimeout, or the caller's deadline if shorter.
func IsServiceRunning(ctx context.Context, name string) (running bool, err error) {
	// Ensure the service name has the .service suffix
	serviceName := ensureServiceSuffix(name)

	ctx, cancel := context.WithTimeout(ctx, jobTimeout)
	defer cancel()
	defer func() { err = timedOut(ctx, err, "report the state of "+serviceName) }()

	conn, err := dbus.NewSystemConnectionContext(ctx)
	if err != nil {
		return false, ErrSystemdConnection.Wrap(err, "failed to connect to systemd")
	}
	defer conn.Close()

	props, err := conn.GetUnitPropertiesContext(ctx, serviceName)
	if err != nil {
		return false, err
	}

	return props["ActiveState"] == "active", nil
}

// ensureServiceSuffix defaults a bare unit name to .service, for callers that
// pass e.g. "foo" instead of "foo.service". A name that already carries any
// systemd unit-type suffix is left unchanged — unconditionally appending
// .service would turn a valid "foo.timer" into the nonexistent
// "foo.timer.service", silently breaking enable/start/stop/disable for every
// non-.service unit type.
func ensureServiceSuffix(name string) string {
	if strings.Contains(name, ".") {
		return name
	}
	return name + ".service"
}

// MaskUnit masks the specified unit, preventing systemd from activating it.
// It is equivalent to running "systemctl mask <unit>".
// The unit name can be provided with or without the appropriate suffix (.service, .swap, etc.).
// It gives up after jobTimeout, or the caller's deadline if shorter.
func MaskUnit(ctx context.Context, name string) (err error) {
	ctx, cancel := context.WithTimeout(ctx, jobTimeout)
	defer cancel()
	defer func() { err = timedOut(ctx, err, "mask "+name) }()

	conn, err := dbus.NewSystemConnectionContext(ctx)
	if err != nil {
		return ErrSystemdConnection.Wrap(err, "failed to connect to systemd")
	}
	defer conn.Close()

	// The second parameter 'false' means not to mask for runtime only, but rather persistently.
	// The third parameter 'true' means to force overwrite existing symlinks.
	_, err = conn.MaskUnitFilesContext(ctx, []string{name}, false, true)
	if err != nil {
		return ErrSystemdOperation.Wrap(err, "failed to mask unit %s", name).
			WithProperty(errorx.RegisterProperty("unit"), name)
	}

	return nil
}

// UnmaskUnit unmasks the specified unit, allowing systemd to activate it again.
// It is equivalent to running "systemctl unmask <unit>".
// The unit name can be provided with or without the appropriate suffix (.service, .swap, etc.).
// It gives up after jobTimeout, or the caller's deadline if shorter.
func UnmaskUnit(ctx context.Context, name string) (err error) {
	ctx, cancel := context.WithTimeout(ctx, jobTimeout)
	defer cancel()
	defer func() { err = timedOut(ctx, err, "unmask "+name) }()

	conn, err := dbus.NewSystemConnectionContext(ctx)
	if err != nil {
		return ErrSystemdConnection.Wrap(err, "failed to connect to systemd")
	}
	defer conn.Close()

	// The second parameter 'false' means not to unmask for runtime only, but rather persistently.
	_, err = conn.UnmaskUnitFilesContext(ctx, []string{name}, false)
	if err != nil {
		return ErrSystemdOperation.Wrap(err, "failed to unmask unit %s", name).
			WithProperty(errorx.RegisterProperty("unit"), name)
	}

	return nil
}
