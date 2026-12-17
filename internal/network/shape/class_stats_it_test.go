// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package shape

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// liveLaneTree is what the test reads from weaver's lane tree in a scratch netns.
type liveLaneTree struct {
	stats        map[string]ClassStat
	watch        string
	backlogText  string // raw `tc -s class show`, with the leaf qdisc's child classes
	backlogStats map[string]ClassStat
}

// Test_ClassStats_ReadsTheLiveLaneTree_Integration is #1257 end to end: the real
// runner reads the counters of weaver's ingress tree, and `shape watch` prints
// its rows. CI runs it on Debian 12 (iproute2 6.1.0, text); the dev VM runs it
// on Debian 13 (6.15.0, JSON).
func Test_ClassStats_ReadsTheLiveLaneTree_Integration(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("This test requires root privileges")
	}
	// Required, not skipped: a missing tc must not pass as a smoke test.
	_, err := os.Stat(tcBin)
	require.NoError(t, err, "the runner execs %s", tcBin)
	ipBin := requireBin(t, ipBinCandidates)
	m := NewManagerWithConfig(Config{
		TCRunner: newExecTCRunner(),
		LockPath: filepath.Join(t.TempDir(), "shape.lock"),
	})

	var got liveLaneTree
	require.NoError(t, inScratchNetns(func() error {
		return readLiveLaneTree(context.Background(), m, ipBin, &got)
	}))

	// Each frame is the UDP payload plus 42 bytes of UDP, IPv4 and Ethernet headers.
	assert.Equal(t, map[string]ClassStat{
		"1:1":  {ClassID: "1:1", Bytes: 17*1042 + 9*642 + 12*442, Packets: 38},
		"1:10": {ClassID: "1:10", Bytes: 17 * 1042, Packets: 17},
		"1:20": {ClassID: "1:20", Bytes: 9 * 642, Packets: 9},
		"1:30": {ClassID: "1:30", Bytes: 12 * 442, Packets: 12},
	}, got.stats)

	for _, row := range []string{"publisher", "backfill-response", "reserve-ingress"} {
		assert.Contains(t, got.watch, row)
	}

	// The leaf qdisc's child classes, as this host's tc prints them.
	t.Logf("tc -s class show dev v0 with traffic queued in 1:30:\n%s", got.backlogText)
	assert.Contains(t, got.backlogText, "parent 130:", "no child class was queued; the read below proves less")
	assert.Len(t, got.backlogStats, 4, "only the HTB classes are read")
	assert.Greater(t, got.backlogStats["1:30"].Packets, uint64(12))
}

// readLiveLaneTree builds weaver's ingress tree on a veth, sends stamped traffic
// through it and reads it back. It runs on the scratch netns thread, so it
// returns errors instead of failing the test.
func readLiveLaneTree(ctx context.Context, m *Manager, ipBin string, got *liveLaneTree) error {
	if err := addVethPair(ctx, ipBin); err != nil {
		return err
	}
	if err := m.applyVethHierarchy(ctx, "v0", "30", "10gbit", []*ClassConfig{
		{Name: "publisher", Rate: "6gbit", Ceil: "10gbit", Prio: 1},
		{Name: "backfill-response", Rate: "3gbit", Ceil: "10gbit", Prio: 2},
		{Name: "reserve-ingress", Rate: "1gbit", Ceil: "10gbit", Prio: 3},
	}); err != nil {
		return err
	}

	// Weaver's nft rules stamp skb->priority with the classid; unstamped traffic
	// falls to the default class 1:30.
	for _, s := range []struct{ prio, n, size, port int }{
		{0x10010, 17, 1000, 5000},
		{0x10020, 9, 600, 6000},
		{0, 12, 400, 7000},
	} {
		if err := sendUDP(s.prio, s.n, s.size, s.port, 1); err != nil {
			return err
		}
	}
	var err error
	if got.stats, err = m.tcRunner.ClassStats(ctx, "v0"); err != nil {
		return err
	}
	var watch bytes.Buffer
	if err := m.WatchClasses(ctx, WatchSpec{Device: DirIngress, Iface: "v0", Interval: 200 * time.Millisecond, Count: 1}, &watch); err != nil {
		return err
	}
	got.watch = watch.String()

	// Throttle 1:30 and queue several flows, so fq_codel dumps child classes.
	if err := m.tcRunner.ClassChange(ctx, "v0", "30", "8kbit", "8kbit", 3); err != nil {
		return err
	}
	if err := sendUDP(0, 40, 1200, 8000, 8); err != nil {
		return err
	}
	out, err := exec.CommandContext(ctx, tcBin, "-s", "class", "show", "dev", "v0").CombinedOutput()
	if err != nil {
		return errors.Join(err, errors.New(string(out)))
	}
	got.backlogText = string(out)
	got.backlogStats, err = m.tcRunner.ClassStats(ctx, "v0")
	return err
}

// addVethPair creates v0 (10.9.0.1/24) and its peer v1, with a static neighbour
// so traffic to 10.9.0.2 leaves v0 without ARP. IPv6 is off first, so no router
// solicitation or MLD report lands in the default class.
func addVethPair(ctx context.Context, ipBin string) error {
	err := os.WriteFile("/proc/sys/net/ipv6/conf/default/disable_ipv6", []byte("1"), 0o644)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, args := range [][]string{
		{"link", "add", "v0", "type", "veth", "peer", "name", "v1"},
		{"link", "set", "v0", "up"},
		{"link", "set", "v1", "up"},
		{"addr", "add", "10.9.0.1/24", "dev", "v0"},
		{"neigh", "add", "10.9.0.2", "lladdr", "02:00:00:00:00:02", "dev", "v0", "nud", "permanent"},
	} {
		if out, err := exec.CommandContext(ctx, ipBin, args...).CombinedOutput(); err != nil {
			return errors.Join(err, errors.New(string(out)))
		}
	}
	return nil
}

// sendUDP sends n datagrams of size bytes to 10.9.0.2, spread over flows ports
// from port, with SO_PRIORITY set to prio.
func sendUDP(prio, n, size, port, flows int) error {
	d := net.Dialer{Control: func(_, _ string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) {
			serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_PRIORITY, prio)
		}); err != nil {
			return err
		}
		return serr
	}}
	payload := make([]byte, size)
	for i := range n {
		conn, err := d.Dial("udp4", net.JoinHostPort("10.9.0.2", strconv.Itoa(port+i%flows)))
		if err != nil {
			return err
		}
		_, err = conn.Write(payload)
		_ = conn.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// inScratchNetns runs fn on a thread in a new network namespace. The thread is
// never unlocked, so Go retires it, and the namespace, when fn returns.
// Processes fn starts inherit the namespace; goroutines it starts do not.
func inScratchNetns(fn func() error) error {
	done := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		if err := syscall.Unshare(syscall.CLONE_NEWNET); err != nil {
			done <- err
			return
		}
		done <- fn()
	}()
	return <-done
}

// requireBin returns the first candidate that exists, or fails the test.
func requireBin(t *testing.T, candidates []string) string {
	t.Helper()
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	require.FailNow(t, "binary not found", "%v", candidates)
	return ""
}
