// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package shape

import "context"

// EnsureTcEgressUnit is a no-op on non-Linux platforms. The bandwidth-shaper oneshot
// unit is a Linux systemd concept; the package compiles and tests on all
// platforms, but the service management calls only run on Linux.
func EnsureTcEgressUnit(_ context.Context) error { return nil }

// RemoveTcEgressUnit is a no-op on non-Linux platforms, for the same reason as
// EnsureTcEgressUnit.
func RemoveTcEgressUnit(_ context.Context) (stopErr, err error) { return nil, nil }

// RestartTcEgressService is a no-op on non-Linux platforms, for the same reason
// as EnsureTcEgressUnit.
func RestartTcEgressService(_ context.Context) error { return nil }
