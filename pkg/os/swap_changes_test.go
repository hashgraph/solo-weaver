// SPDX-License-Identifier: Apache-2.0

//go:build linux

package os

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hashgraph/solo-weaver/pkg/fsx"
)

// fakeSwapHost stands in for the kernel and systemd: active holds what
// /proc/swaps lists (path to priority) and order the order it lists them in,
// units the active swap units, links the unit links in the unit directory
// (unit to target; a mask is a link to /dev/null), and every call is recorded.
type fakeSwapHost struct {
	active   map[string]int
	order    []string
	units    []string
	links    map[string]string
	swapOns  []swapOnCall
	swapOffs []string
	unmasks  []string
	reloads  int
}

type swapOnCall struct {
	path  string
	flags uintptr
}

// useFakeSwapHost points fstab and /proc/swaps at temp files and replaces the
// syscalls and systemd calls. fstab is written as given; active lists the swaps
// that are on.
func useFakeSwapHost(t *testing.T, fstab string, active ...ActiveSwap) *fakeSwapHost {
	t.Helper()
	dir := t.TempDir()
	host := &fakeSwapHost{active: map[string]int{}, links: map[string]string{}}
	for _, a := range active {
		host.active[a.Path] = a.Priority
		host.order = append(host.order, a.Path)
	}

	origFstab, origSwaps := fstabFile, swapsFile
	origOn, origOff, origUnits, origReload := swapOnFn, swapOffFn, activeSwapUnitsFn, daemonReloadFn
	origLink, origMask, origUnmask, origSymlink := unitLinkFn, maskUnitFn, unmaskUnitFn, symlinkFn
	t.Cleanup(func() {
		fstabFile, swapsFile = origFstab, origSwaps
		swapOnFn, swapOffFn, activeSwapUnitsFn, daemonReloadFn = origOn, origOff, origUnits, origReload
		unitLinkFn, maskUnitFn, unmaskUnitFn, symlinkFn = origLink, origMask, origUnmask, origSymlink
	})

	fstabFile = filepath.Join(dir, "fstab")
	require.NoError(t, os.WriteFile(fstabFile, []byte(fstab), 0o644))
	swapsFile = filepath.Join(dir, "swaps")
	host.writeProcSwaps(t)

	swapOnFn = func(path string, flags uintptr) error {
		host.swapOns = append(host.swapOns, swapOnCall{path, flags})
		host.active[path] = -2
		return nil
	}
	swapOffFn = func(path string) error {
		host.swapOffs = append(host.swapOffs, path)
		if _, on := host.active[path]; !on {
			return syscall.EINVAL
		}
		delete(host.active, path)
		return nil
	}
	activeSwapUnitsFn = func(context.Context) ([]string, error) { return host.units, nil }
	daemonReloadFn = func(context.Context) error { host.reloads++; return nil }
	unitLinkFn = func(name string) (string, error) { return host.links[name], nil }
	maskUnitFn = func(_ context.Context, name string) error { host.links[name] = os.DevNull; return nil }
	unmaskUnitFn = func(_ context.Context, name string) error {
		host.unmasks = append(host.unmasks, name)
		if host.links[name] == os.DevNull {
			delete(host.links, name)
		}
		return nil
	}
	symlinkFn = func(target, link string) error {
		name := filepath.Base(link)
		if _, taken := host.links[name]; taken {
			return syscall.EEXIST
		}
		host.links[name] = target
		return nil
	}
	return host
}

func (h *fakeSwapHost) writeProcSwaps(t *testing.T) {
	t.Helper()
	var b strings.Builder
	b.WriteString("Filename\t\t\t\tType\t\tSize\t\tUsed\t\tPriority\n")
	for _, path := range h.order {
		if prio, on := h.active[path]; on {
			b.WriteString(fmt.Sprintf("%s\tfile\t\t1048572\t\t0\t\t%d\n", path, prio))
		}
	}
	require.NoError(t, os.WriteFile(swapsFile, []byte(b.String()), 0o644))
}

// swapImage creates a file to stand in for a swap file, so fstab specs resolve.
func swapImage(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "swap.img")
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	real, err := filepath.EvalSymlinks(path)
	require.NoError(t, err)
	return real
}

func readFstab(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(fstabFile)
	require.NoError(t, err)
	return string(b)
}

// Rollback scope: swap that was off stays off. Only the fstab line this run
// commented out comes back.
func TestRestoreSwap_SwapThatWasOffStaysOff(t *testing.T) {
	img := swapImage(t)
	fstab := "UUID=root / ext4 defaults 0 1\n" + img + " none swap sw 0 0\n"
	host := useFakeSwapHost(t, fstab)

	changes, err := DisableSwap(context.Background())
	require.NoError(t, err)
	require.Equal(t, "UUID=root / ext4 defaults 0 1\n#"+img+" none swap sw 0 0\n", readFstab(t))
	assert.Equal(t, []string{img}, host.swapOffs, "the fstab entry is tried even though it is off")
	assert.Equal(t, SwapChanges{FstabLines: []FstabLine{{Original: img + " none swap sw 0 0", Occurrence: 1}}}, changes,
		"a swapoff that found the swap off is not a change")

	require.NoError(t, RestoreSwap(context.Background(), changes))
	assert.Equal(t, fstab, readFstab(t))
	assert.Empty(t, host.swapOns, "swap was off before the run")
}

// Rollback scope: swap sources the admin had already commented out or masked
// are left alone; what this run turned off comes back with its priority.
func TestRestoreSwap_LeavesTheAdminsSwapSourcesAlone(t *testing.T) {
	on := swapImage(t)
	adminLine := "#/gone.img none swap sw 0 0" // device removed, commented out by hand
	fstab := on + " none swap sw,pri=10 0 0\n" + adminLine + "\n"
	host := useFakeSwapHost(t, fstab, ActiveSwap{Path: on, Priority: 10})
	host.units = []string{"on.swap", "admin.swap"}
	host.links["admin.swap"] = os.DevNull

	changes, err := DisableSwap(context.Background())
	require.NoError(t, err)
	assert.Empty(t, host.active, "DisableSwap must turn swap off")

	require.NoError(t, RestoreSwap(context.Background(), changes))
	assert.Equal(t, fstab, readFstab(t))
	assert.Equal(t, []string{"on.swap"}, host.unmasks, "admin.swap was masked before the run")
	assert.Equal(t, os.DevNull, host.links["admin.swap"])
	assert.Equal(t, []swapOnCall{{on, swapFlagPrefer | 10}}, host.swapOns)
}

// A swap with an automatic (negative) priority is turned back on without one,
// so the kernel assigns it again.
func TestRestoreSwap_AutomaticPriorityStaysAutomatic(t *testing.T) {
	on := swapImage(t)
	host := useFakeSwapHost(t, on+" none swap sw 0 0\n", ActiveSwap{Path: on, Priority: -2})

	changes, err := DisableSwap(context.Background())
	require.NoError(t, err)
	require.NoError(t, RestoreSwap(context.Background(), changes))
	assert.Equal(t, []swapOnCall{{on, 0}}, host.swapOns)
}

// unitFileLink reads the link MaskUnit writes or replaces: a mask is a link to
// /dev/null, and a regular file or no file is no link.
func TestUnitFileLink(t *testing.T) {
	orig := systemdUnitDir
	systemdUnitDir = t.TempDir()
	t.Cleanup(func() { systemdUnitDir = orig })
	require.NoError(t, os.Symlink("/dev/null", filepath.Join(systemdUnitDir, "masked.swap")))
	require.NoError(t, os.WriteFile(filepath.Join(systemdUnitDir, "regular.swap"), []byte("[Swap]\n"), 0o644))
	require.NoError(t, os.Symlink("/opt/units/linked.swap", filepath.Join(systemdUnitDir, "linked.swap")))

	for name, want := range map[string]string{"masked.swap": "/dev/null", "regular.swap": "", "linked.swap": "/opt/units/linked.swap", "missing.swap": ""} {
		got, err := unitFileLink(name)
		require.NoError(t, err, name)
		assert.Equal(t, want, got, name)
	}
}

// Masking a unit an admin linked into the unit directory replaces the link;
// the restore unmasks it and puts the admin's link back.
func TestRestoreSwap_PutsBackAUnitLinkTheMaskReplaced(t *testing.T) {
	on := swapImage(t)
	host := useFakeSwapHost(t, "", ActiveSwap{Path: on, Priority: -2})
	host.units = []string{"opt-swap.swap"}
	host.links["opt-swap.swap"] = "/opt/units/opt-swap.swap"

	changes, err := DisableSwap(context.Background())
	require.NoError(t, err)
	require.Equal(t, os.DevNull, host.links["opt-swap.swap"])

	require.NoError(t, RestoreSwap(context.Background(), changes))
	assert.Equal(t, "/opt/units/opt-swap.swap", host.links["opt-swap.swap"])
}

// A link that can't be put back is named in the error; the rest is restored.
func TestRestoreSwap_NamesALinkItCouldNotPutBack(t *testing.T) {
	on := swapImage(t)
	host := useFakeSwapHost(t, "", ActiveSwap{Path: on, Priority: -2})
	symlinkFn = func(string, string) error { return syscall.EACCES }

	err := RestoreSwap(context.Background(), SwapChanges{
		SwapsOff:      []ActiveSwap{{Path: on, Priority: -2}},
		MaskedUnits:   []string{"opt-swap.swap"},
		ReplacedLinks: map[string]string{"opt-swap.swap": "/opt/units/opt-swap.swap"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "/opt/units/opt-swap.swap")
	assert.Equal(t, []swapOnCall{{on, 0}}, host.swapOns)
}

// The restore puts back each line this run commented out byte for byte, and
// only those lines: indentation, CRLF and a missing final newline survive, an
// admin's "#x" stays commented even when a live "x" with the same text was
// commented next to it, and "# x" is never treated as a swap entry.
func TestRestoreSwap_RestoresExactlyTheLinesItCommented(t *testing.T) {
	img := swapImage(t)
	entry := img + " none swap sw 0 0"
	cases := map[string]string{
		"indented":                 "  " + entry + "\n",
		"crlf":                     entry + "\r\n",
		"no final newline":         entry,
		"admin copy above":         "#" + entry + "\n" + entry + "\n",
		"admin copy below":         entry + "\n#" + entry + "\n",
		"two live copies":          entry + "\n" + entry + "\n",
		"double hash":              "##" + entry + "\n" + entry + "\n",
		"hash and space":           "# " + entry + "\n" + entry + "\n",
		"indented admin copy":      "\t#" + entry + "\n" + entry + "\n",
		"other lines kept as they": "UUID=r / ext4 defaults 0 1\n\n# comment\n" + entry + "\n/dev/sdb1 /data xfs defaults 0 2\n",
	}
	for name, fstab := range cases {
		t.Run(name, func(t *testing.T) {
			host := useFakeSwapHost(t, fstab)

			changes, err := DisableSwap(context.Background())
			require.NoError(t, err)
			require.NotEqual(t, fstab, readFstab(t), "DisableSwap must comment out the live entry")

			require.NoError(t, RestoreSwap(context.Background(), changes))
			assert.Equal(t, fstab, readFstab(t))
			assert.Empty(t, host.swapOns)
		})
	}
}

// fstab is rewritten in place of its target: a symlinked /etc/fstab stays a
// link, and the file keeps its mode.
func TestDisableSwap_KeepsAnFstabSymlinkAndMode(t *testing.T) {
	img := swapImage(t)
	fstab := img + " none swap sw 0 0\n"
	useFakeSwapHost(t, fstab)
	target := filepath.Join(t.TempDir(), "fstab.real")
	require.NoError(t, os.WriteFile(target, []byte(fstab), 0o600))
	require.NoError(t, os.Remove(fstabFile))
	require.NoError(t, os.Symlink(target, fstabFile))

	_, err := DisableSwap(context.Background())
	require.NoError(t, err)

	fi, err := os.Lstat(fstabFile)
	require.NoError(t, err)
	assert.Equal(t, os.ModeSymlink, fi.Mode()&os.ModeSymlink, "fstab must stay a symlink")
	info, err := os.Stat(target)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	assert.Equal(t, "#"+fstab, readFstab(t))
}

// Another step's fstab rewrite drops carriage returns (internal/mount reads
// lines with bufio.Scanner); the line this run commented is still found.
func TestRestoreSwap_FindsALineWhoseCarriageReturnWasDropped(t *testing.T) {
	img := swapImage(t)
	host := useFakeSwapHost(t, "UUID=r / ext4 defaults 0 1\r\n"+img+" none swap sw 0 0\r\n")

	changes, err := DisableSwap(context.Background())
	require.NoError(t, err)
	stripped := strings.ReplaceAll(readFstab(t), "\r", "")
	require.NoError(t, os.WriteFile(fstabFile, []byte(stripped), 0o644))

	require.NoError(t, RestoreSwap(context.Background(), changes))
	assert.Equal(t, "UUID=r / ext4 defaults 0 1\n"+img+" none swap sw 0 0\n", readFstab(t))
	assert.Empty(t, host.swapOns)
}

// A host with no /etc/fstab (swap from a unit or a manual swapon) has its swap
// turned off and back on; the missing file is not an error.
func TestRestoreSwap_HostWithoutFstab(t *testing.T) {
	on := swapImage(t)
	host := useFakeSwapHost(t, "", ActiveSwap{Path: on, Priority: -2})
	require.NoError(t, os.Remove(fstabFile))

	changes, err := DisableSwap(context.Background())
	require.NoError(t, err)
	require.NoError(t, RestoreSwap(context.Background(), changes))
	assert.Equal(t, []swapOnCall{{on, 0}}, host.swapOns)
	assert.NoFileExists(t, fstabFile)
}

// An indented "#" line is a comment: DisableSwap leaves it alone and does not
// record it as a change.
func TestDisableSwap_LeavesAnIndentedCommentAlone(t *testing.T) {
	fstab := "  #/old.img none swap sw 0 0\n\t#/older.img none swap sw 0 0\n"
	useFakeSwapHost(t, fstab)

	changes, err := DisableSwap(context.Background())
	require.NoError(t, err)
	assert.Equal(t, fstab, readFstab(t))
	assert.True(t, changes.IsEmpty(), "%+v", changes)
}

// A DisableSwap that fails midway returns what it changed before the failure,
// and RestoreSwap undoes exactly that.
func TestDisableSwap_MidwayFailureReturnsWhatItChanged(t *testing.T) {
	first, second := swapImage(t), swapImage(t)
	fstab := first + " none swap sw 0 0\n" + second + " none swap sw 0 0\n"
	host := useFakeSwapHost(t, fstab, ActiveSwap{Path: first, Priority: 5}, ActiveSwap{Path: second, Priority: 5})
	host.units = []string{"first.swap"}
	off := swapOffFn
	swapOffFn = func(path string) error {
		if path == second {
			return syscall.ENOMEM
		}
		return off(path)
	}

	changes, err := DisableSwap(context.Background())
	require.Error(t, err)
	assert.Equal(t, []string{"first.swap"}, changes.MaskedUnits)
	assert.Len(t, changes.SwapsOff, 1, "only the swap that was turned off")
	assert.Equal(t, fstab, readFstab(t), "fstab is not reached")

	require.NoError(t, RestoreSwap(context.Background(), changes))
	assert.Equal(t, []string{"first.swap"}, host.unmasks)
	assert.Equal(t, []swapOnCall{{first, swapFlagPrefer | 5}}, host.swapOns)
}

// One item that can't be restored doesn't stop the others: RestoreSwap restores
// everything it can, then returns every failure, naming each item. A swap
// whose device is gone is ErrSwapDeviceNotFound.
func TestRestoreSwap_RestoresWhatItCanAndNamesTheRest(t *testing.T) {
	kept := swapImage(t)
	fstab := "#/kept.img none swap sw 0 0\n" // the other recorded line was removed by hand
	host := useFakeSwapHost(t, fstab)
	unmask := unmaskUnitFn
	unmaskUnitFn = func(ctx context.Context, name string) error {
		if name == "stuck.swap" {
			return syscall.EACCES
		}
		return unmask(ctx, name)
	}
	on := swapOnFn
	swapOnFn = func(path string, flags uintptr) error {
		if path == "/gone.img" {
			return syscall.ENOENT
		}
		return on(path, flags)
	}
	changes := SwapChanges{
		SwapsOff:    []ActiveSwap{{Path: "/gone.img", Priority: -2}, {Path: kept, Priority: -2}},
		FstabLines:  []FstabLine{{Original: "/removed.img none swap sw 0 0", Occurrence: 1}, {Original: "/kept.img none swap sw 0 0", Occurrence: 1}},
		MaskedUnits: []string{"stuck.swap", "ok.swap"},
	}

	err := RestoreSwap(context.Background(), changes)

	require.Error(t, err)
	assert.Equal(t, "/kept.img none swap sw 0 0\n", readFstab(t))
	assert.Equal(t, []string{"ok.swap"}, host.unmasks, "the unit after the failed one is still unmasked")
	assert.Equal(t, []swapOnCall{{kept, 0}}, host.swapOns, "the swap after the gone one is still turned on")
	assert.Equal(t, 1, host.reloads)
	assert.ErrorIs(t, err, ErrSwapDeviceNotFound.New(""), "a gone device is classified")
	for _, item := range []string{"/gone.img", "stuck.swap", "/removed.img none swap sw 0 0"} {
		assert.Contains(t, err.Error(), item)
	}
}

// A swap turned back on before the restore: swapon fails with EBUSY, and since
// /proc/swaps lists it, it counts as restored.
func TestRestoreSwap_SwapAlreadyBackOnCountsAsRestored(t *testing.T) {
	img := swapImage(t)
	host := useFakeSwapHost(t, "", ActiveSwap{Path: img, Priority: -2})
	swapOnFn = func(path string, flags uintptr) error {
		host.swapOns = append(host.swapOns, swapOnCall{path, flags})
		return syscall.EBUSY
	}

	err := RestoreSwap(context.Background(), SwapChanges{SwapsOff: []ActiveSwap{{Path: img, Priority: 5}}})

	require.NoError(t, err)
	assert.Equal(t, []swapOnCall{{img, swapFlagPrefer | 5}}, host.swapOns)
}

// EBUSY for a swap /proc/swaps doesn't list is a failure that names the swap.
func TestRestoreSwap_BusySwapNotListedStaysAFailure(t *testing.T) {
	img := swapImage(t)
	useFakeSwapHost(t, "")
	swapOnFn = func(string, uintptr) error { return syscall.EBUSY }

	err := RestoreSwap(context.Background(), SwapChanges{SwapsOff: []ActiveSwap{{Path: img, Priority: -2}}})

	require.Error(t, err)
	assert.ErrorIs(t, err, ErrSwapUnknownSyscall.New(""))
	assert.Contains(t, err.Error(), img)
}

// EBUSY when /proc/swaps can't be read is a failure that names the swap.
func TestRestoreSwap_BusySwapStaysAFailureWhenProcSwapsCantBeRead(t *testing.T) {
	img := swapImage(t)
	useFakeSwapHost(t, "", ActiveSwap{Path: img, Priority: -2})
	require.NoError(t, os.Remove(swapsFile))
	swapOnFn = func(string, uintptr) error { return syscall.EBUSY }

	err := RestoreSwap(context.Background(), SwapChanges{SwapsOff: []ActiveSwap{{Path: img, Priority: -2}}})

	require.Error(t, err)
	assert.ErrorIs(t, err, ErrSwapUnknownSyscall.New(""))
	assert.Contains(t, err.Error(), img)
}

// fstab removed between disable and restore: the lines this run commented out
// are reported as not restored, and no fstab is created.
func TestRestoreSwap_ReportsLinesWhenFstabIsGone(t *testing.T) {
	useFakeSwapHost(t, "")
	require.NoError(t, os.Remove(fstabFile))

	err := RestoreSwap(context.Background(), SwapChanges{FstabLines: []FstabLine{{Original: "/swap.img none swap sw 0 0", Occurrence: 1}}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "/swap.img none swap sw 0 0")
	assert.NoFileExists(t, fstabFile)
}

// A unit that fails to mask doesn't stop the others, and the record keeps the
// ones that were masked; a unit that can't be checked is not masked.
func TestDisableSwap_PartialMaskIsRecorded(t *testing.T) {
	host := useFakeSwapHost(t, "")
	host.units = []string{"a.swap", "bad.swap", "unknown.swap", "exists.swap", "c.swap"}
	mask, link := maskUnitFn, unitLinkFn
	maskUnitFn = func(ctx context.Context, name string) error {
		switch name {
		case "bad.swap":
			return syscall.EACCES
		case "exists.swap":
			return ErrSystemdOperation.New("Failed to mask: File exists")
		}
		return mask(ctx, name)
	}
	unitLinkFn = func(name string) (string, error) {
		if name == "unknown.swap" {
			return "", syscall.EACCES
		}
		return link(name)
	}

	changes, err := DisableSwap(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bad.swap")
	assert.Contains(t, err.Error(), "unknown.swap")
	assert.Equal(t, []string{"a.swap", "c.swap"}, changes.MaskedUnits)
	assert.Empty(t, host.links["unknown.swap"])
}

// A write whose directory sync failed still replaced fstab: the record keeps
// the lines it commented out, so the rollback restores them.
func TestDisableSwap_FailedSyncKeepsTheCommentedLines(t *testing.T) {
	img := swapImage(t)
	fstab := img + " none swap sw 0 0\n"
	useFakeSwapHost(t, fstab)
	orig := atomicWriteFileFn
	t.Cleanup(func() { atomicWriteFileFn = orig })
	atomicWriteFileFn = func(path string, payload []byte, perm os.FileMode) error {
		require.NoError(t, os.WriteFile(path, payload, perm))
		return fsx.FileSyncError.New("sync failed")
	}

	changes, err := DisableSwap(context.Background())
	require.Error(t, err)
	require.Equal(t, "#"+fstab, readFstab(t))
	require.Len(t, changes.FstabLines, 1)

	atomicWriteFileFn = orig
	require.NoError(t, RestoreSwap(context.Background(), changes))
	assert.Equal(t, fstab, readFstab(t))
}

// A write that failed before replacing fstab leaves it as it was, and the
// record holds no lines.
func TestDisableSwap_FailedWriteRecordsNoLines(t *testing.T) {
	img := swapImage(t)
	fstab := img + " none swap sw 0 0\n"
	useFakeSwapHost(t, fstab)
	orig := atomicWriteFileFn
	t.Cleanup(func() { atomicWriteFileFn = orig })
	atomicWriteFileFn = func(string, []byte, os.FileMode) error { return fsx.FileWriteError.New("disk full") }

	changes, err := DisableSwap(context.Background())
	require.Error(t, err)
	assert.Equal(t, fstab, readFstab(t))
	assert.Empty(t, changes.FstabLines)
}
