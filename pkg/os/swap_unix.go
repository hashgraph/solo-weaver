// SPDX-License-Identifier: Apache-2.0

//go:build linux

package os

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/coreos/go-systemd/v22/dbus"
	"github.com/joomcode/errorx"
	"golang.org/x/sys/unix"

	"github.com/hashgraph/solo-weaver/pkg/fsx"
)

// SwapOff exit code: https://github.com/util-linux/util-linux/blob/master/sys-utils/swapoff.c#L43-L49
// SwapOn Flags: https://github.com/util-linux/util-linux/blob/57d59a5cd5ba6c0b32cae27f5ce48241274f6e6e/sys-utils/swapon.c#L50-L63
const (
	SWAP_EX_ENOMEM  = 2  // swapoff failed due to OOM
	SWAP_EX_FAILURE = 4  // swapoff failed due to other reason
	SWAP_EX_USAGE   = 16 // usage/permissions/syntax error

	SWAPON_FLAG_DISCARD       = 0x10000 // enable discard for swap
	SWAPON_FLAG_DISCARD_ONCE  = 0x20000 // discard swap area at swapon-time
	SWAPON_FLAG_DISCARD_PAGES = 0x40000 // discard page-clusters after use

	ETC_LOCATION           = "/etc"
	FSTAB_LOCATION         = "/etc/fstab"
	PROC_SWAPS_LOCATION    = "/proc/swaps"
	DISK_BY_UUID_LOCATION  = "/dev/disk/by-uuid"
	DISK_BY_LABEL_LOCATION = "/dev/disk/by-label"

	// swapon(2) flags to set a priority: SWAP_FLAG_PREFER plus the priority in
	// the low bits. Not in golang.org/x/sys/unix.
	swapFlagPrefer   = 0x8000
	swapFlagPrioMask = 0x7fff

	SwapCommentPrefix  = "#" // prefix used when commenting out swap lines in fstab
	swapEntryMinFields = 4
	swapEntryTypeIndex = 2
	swapEntryType      = "swap"
)

var (
	// these are put in variables for easier testing/mocking
	fstabFile      = FSTAB_LOCATION
	swapsFile      = PROC_SWAPS_LOCATION
	uuidLookupDir  = DISK_BY_UUID_LOCATION
	labelLookupDir = DISK_BY_LABEL_LOCATION
	systemdUnitDir = "/etc/systemd/system"
)

// The kernel and systemd calls DisableSwap and RestoreSwap make, in variables so
// unit tests can fake the host.
var (
	swapOnFn          = sysSwapOn
	swapOffFn         = sysSwapOff
	activeSwapUnitsFn = getActiveSwapUnits
	daemonReloadFn    = DaemonReload
	unitLinkFn        = unitFileLink
	maskUnitFn        = MaskUnit
	unmaskUnitFn      = UnmaskUnit
	atomicWriteFileFn = fsx.AtomicWriteFile
	symlinkFn         = os.Symlink
)

// sysSwapOn calls the swapon syscall on the given path with the given flags.
// The return error is the errno from the syscall, or nil on success.
// It assumes path is resolved/normalized (no UUID= or LABEL=)
func sysSwapOn(path string, flags uintptr) error {
	bp, err := unix.BytePtrFromString(path)
	if err != nil {
		return err
	}

	_, _, e := syscall.Syscall(unix.SYS_SWAPON, uintptr(unsafe.Pointer(bp)), flags, 0)
	if e != 0 {
		return e
	}
	return nil
}

// sysSwapOff calls the swapoff syscall on the given path.
// The return error is the errno from the syscall, or nil on success.
// It assumes path is resolved/normalized (no UUID= or LABEL=)
func sysSwapOff(path string) error {
	bp, err := unix.BytePtrFromString(path)
	if err != nil {
		return err
	}

	_, _, en := syscall.Syscall(unix.SYS_SWAPOFF, uintptr(unsafe.Pointer(bp)), 0, 0)
	if en != 0 {
		return en
	}
	return nil
}

// resolveSpec resolves fstab specs like UUID=xxxx, LABEL=xxxx, or normal paths
// to actual device paths. It returns the resolved path or an error if not found.
// It uses /dev/disk/by-uuid and /dev/disk/by-label for lookups.
// If the spec is already a path, it verifies it exists and returns the real path.
// On error, it returns an empty string and a wrapped errorx error with details.
func resolveSpec(spec string) (string, error) {
	if spec == "" {
		return "", errorx.IllegalArgument.New("spec cannot be empty")
	}

	if strings.HasPrefix(spec, "UUID=") {
		uuid := strings.TrimPrefix(spec, "UUID=")
		path := filepath.Join(uuidLookupDir, uuid)
		if realPath, err := filepath.EvalSymlinks(path); err == nil {
			return realPath, nil
		}

		return "", ErrSwapDeviceNotFound.New("device with UUID %s not found in %s", uuid, uuidLookupDir)
	}

	if strings.HasPrefix(spec, "LABEL=") {
		label := strings.TrimPrefix(spec, "LABEL=")
		path := filepath.Join(labelLookupDir, label)
		if realPath, err := filepath.EvalSymlinks(path); err == nil {
			return realPath, nil
		}

		return "", ErrSwapDeviceNotFound.New("device with LABEL %s not found in %s", label, labelLookupDir)
	}

	// Already a path
	if realPath, err := filepath.EvalSymlinks(spec); err == nil {
		return realPath, nil
	}

	return "", ErrSwapDeviceNotFound.New("failed to resolve device %s", spec)
}

// parseProcSwaps parses /proc/swaps and returns slice of normalized swap source strings.
func parseProcSwaps() ([]string, error) {
	entries, err := parseProcSwapEntries()
	if err != nil {
		return nil, err
	}
	var swaps []string
	for _, e := range entries {
		swaps = append(swaps, e.Path)
	}
	return swaps, nil
}

// parseProcSwapEntries parses /proc/swaps and returns each swap with its
// normalized path and its priority.
func parseProcSwapEntries() ([]ActiveSwap, error) {
	f, err := os.Open(swapsFile)
	if err != nil {
		return nil, ErrFileInaccessible.Wrap(err, "failed to open %s", swapsFile)
	}
	defer f.Close()

	var swaps []ActiveSwap
	scanner := bufio.NewScanner(f)
	if !scanner.Scan() {
		return swaps, nil // empty file or missing header line; first line (header) is always skipped if present
	}
	for scanner.Scan() {
		line := scanner.Text()
		fields := strings.Fields(line)
		if len(fields) < 1 {
			continue
		}
		dev := fields[0]
		// Normalize symlinks
		if real, err := filepath.EvalSymlinks(dev); err == nil {
			dev = real
		}
		// Columns: Filename Type Size Used Priority. A missing or unreadable
		// priority counts as automatic (negative).
		priority := -1
		if len(fields) >= 5 {
			if p, err := strconv.Atoi(fields[4]); err == nil {
				priority = p
			}
		}
		swaps = append(swaps, ActiveSwap{Path: dev, Priority: priority})
	}

	if err = scanner.Err(); err != nil {
		return nil, ErrFileRead.Wrap(err, "failed to scan %s", swapsFile)
	}
	return swaps, nil
}

// parseFstabSwaps parses /etc/fstab and returns slice of fs_spec strings for entries with vfstype == "swap".
func parseFstabSwaps() ([]string, error) {
	f, err := os.Open(fstabFile)
	if err != nil {
		// some systems may not have /etc/fstab; treat as empty
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, ErrFileInaccessible.Wrap(err, "failed to open %s", fstabFile)
	}
	defer f.Close()

	var swaps []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()

		// remove any comment portion
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}

		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		fsSpec := fields[0]
		fsVfstype := fields[2]
		if fsVfstype == "swap" {
			resolved, err := resolveSpec(fsSpec)
			if err != nil {
				return nil, err
			}

			swaps = append(swaps, resolved)
		}
	}

	if err = scanner.Err(); err != nil {
		return nil, ErrFileRead.Wrap(err, "failed to scan %s", fstabFile)
	}

	return swaps, nil
}

// check if a given spec is active swap by looking at /proc/swaps listing
// it assumes both spec and activeSwaps are resolved/normalized paths (no UUID= or LABEL=)
func isActiveSwap(spec string, activeSwaps []string) bool {
	for _, s := range activeSwaps {
		if s == spec {
			return true
		}
	}

	return false
}

// isSwapEntry returns true if the line is a valid swap entry in fstab.
func isSwapEntry(line string) bool {
	fields := strings.Fields(line)
	return len(fields) >= swapEntryMinFields && fields[swapEntryTypeIndex] == swapEntryType
}

func handleSyscallErr(err error, path string, operationName string) error {
	if err == nil {
		return nil
	}

	var resultErr error // error to be returned
	if errCode, ok := err.(syscall.Errno); ok {
		switch {
		case errors.Is(errCode, syscall.EPERM):
			resultErr = ErrSwapNotSuperUser.Wrap(err, "%s: %s failed, not super user", path, operationName).
				WithProperty(PathProperty, path).
				WithProperty(SysErrorCodeProperty, SWAP_EX_USAGE)
			return resultErr
		case errors.Is(errCode, syscall.ENOMEM):
			resultErr = ErrSwapOutOfMemory.Wrap(err, "%s: %s failed, cannot allocate memory", path, operationName).
				WithProperty(PathProperty, path).
				WithProperty(SysErrorCodeProperty, SWAP_EX_ENOMEM)
			return resultErr
		case errors.Is(errCode, syscall.EINVAL):
			resultErr = ErrInvalidSwapFile.Wrap(err, "%s: %s failed, invalid swap file", path, operationName).
				WithProperty(PathProperty, path).
				WithProperty(SysErrorCodeProperty, SWAP_EX_FAILURE)
			return resultErr
		default:
			resultErr = ErrSwapUnknownSyscall.Wrap(err, "%s: %s failed, unknown syscall error", path, operationName).
				WithProperty(PathProperty, path).
				WithProperty(SysErrorCodeProperty, SWAP_EX_FAILURE)
			return resultErr
		}
	}

	resultErr = ErrNonSyscall.Wrap(err, "%s: %s failed, non syscall error", path, operationName).
		WithProperty(PathProperty, path).
		WithProperty(SysErrorCodeProperty, SWAP_EX_FAILURE)

	return resultErr
}

// SwapOff performs swapoff for a single path
// On success, it returns SWAP_EX_OK and nil error.
// On error, it returns a non-zero status code and a wrapped errorx error with details.
func SwapOff(path string) error {
	err := swapOffFn(path)
	return handleSyscallErr(err, path, "swapoff")
}

// SwapOffAll attempts to disable all swap devices/files on the system based on /proc/swaps and /etc/fstab.
func SwapOffAll() error {
	return swapOffAll(&SwapChanges{})
}

// swapOffAll is SwapOffAll recording in changes each swap it turned off.
func swapOffAll(changes *SwapChanges) error {
	// 1) swapOff everything listed in /proc/swaps (quiet, but track status)
	activeSwaps, err := parseProcSwapEntries()
	if err != nil {
		return err
	}

	activePaths := make([]string, 0, len(activeSwaps))
	for _, src := range activeSwaps {
		activePaths = append(activePaths, src.Path)
		if err = SwapOff(src.Path); err != nil {
			return err // fail first
		}
		changes.SwapsOff = append(changes.SwapsOff, src)
	}

	// 2) also check /etc/fstab for swap entries and call swapoff on them if not active.
	// These were off already, so they are not recorded.
	fstabSwaps, err := parseFstabSwaps()
	if err != nil {
		return err
	}

	for _, spec := range fstabSwaps {
		// If spec is currently active swap, we already attempted swapOff earlier, so a nop.
		if isActiveSwap(spec, activePaths) {
			continue
		}

		err = SwapOff(spec)
		if err != nil {
			if errorx.IsOfType(err, ErrSwapDeviceNotFound) || errorx.IsOfType(err, ErrInvalidSwapFile) {
				// Device not found or invalid swap file, safe to ignore
				continue
			}

			return err
		}
	}

	return nil
}

// swapOnFlags returns the swapon(2) flags that give a swap back the priority
// /proc/swaps listed for it. A negative priority was assigned by the kernel, so
// it is left for the kernel to assign again.
func swapOnFlags(priority int) int {
	if priority < 0 {
		return 0
	}
	return swapFlagPrefer | (priority & swapFlagPrioMask)
}

func SwapOn(path string, flags int) error {
	err := swapOnFn(path, uintptr(flags))
	return handleSyscallErr(err, path, "swapon")
}

// rewriteFstab reads /etc/fstab, passes its lines to transform and writes the
// result back when it differs. Lines are split on "\n" only, so every byte of a
// line transform leaves alone is kept. The write replaces the file whole, so a
// failed write leaves it as it was, except when only the directory sync failed:
// then the file was replaced, and rewriteFstab reports it written along with
// the error. A symlinked fstab is written at its target. A missing fstab has no
// lines and is not created. It reports whether the file was written.
func rewriteFstab(transform func(lines []string) []string) (bool, error) {
	path, err := filepath.EvalSymlinks(fstabFile)
	if errors.Is(err, os.ErrNotExist) {
		transform([]string{""}) // no lines, but transform still learns what it didn't find
		return false, nil
	}
	if err != nil {
		return false, ErrFileInaccessible.Wrap(err, "failed to resolve fstab file: %s", fstabFile)
	}

	input, err := os.ReadFile(path)
	if err != nil {
		return false, ErrFileInaccessible.Wrap(err, "failed to read fstab file: %s", path)
	}

	info, err := os.Stat(path)
	if err != nil {
		return false, ErrFileInaccessible.Wrap(err, "failed to stat fstab file: %s", path)
	}

	original := string(input)
	output := strings.Join(transform(strings.Split(original, "\n")), "\n")
	if output == original {
		return false, nil
	}

	if err = atomicWriteFileFn(path, []byte(output), info.Mode().Perm()); err != nil {
		return errorx.IsOfType(err, fsx.FileSyncError), ErrFileWrite.Wrap(err, "failed to write fstab file: %s", path)
	}
	return true, nil
}

// commentOutSwapLines comments out every uncommented swap entry in lines and
// returns the new lines with a record of each line it changed. A line whose
// first non-blank character is "#" is a comment and is left alone.
func commentOutSwapLines(lines []string) ([]string, []FstabLine) {
	out := make([]string, len(lines))
	var changed []FstabLine
	seen := map[string]int{} // commented text, without "\r" -> how many lines so far
	for i, line := range lines {
		out[i] = line
		if isSwapEntry(line) && !strings.HasPrefix(strings.TrimLeft(line, " \t"), SwapCommentPrefix) {
			out[i] = SwapCommentPrefix + line
		}
		key := strings.TrimSuffix(out[i], "\r")
		seen[key]++
		if out[i] != line {
			changed = append(changed, FstabLine{Original: line, Occurrence: seen[key]})
		}
	}
	return out, changed
}

// uncommentFstabLines puts back the original text of each recorded line, found
// as the Occurrence-th line reading "#" + Original, and returns the recorded
// lines it could not find. A trailing "\r" is ignored
// when matching and kept as the line has it now, since another writer of
// /etc/fstab may have dropped it in between.
func uncommentFstabLines(lines []string, recorded []FstabLine) (out []string, missing []FstabLine) {
	out = append([]string(nil), lines...)
	for _, rec := range recorded {
		found := false
		original := strings.TrimSuffix(rec.Original, "\r")
		want := SwapCommentPrefix + original
		n := 0
		for i, line := range lines {
			bare := strings.TrimSuffix(line, "\r")
			if bare != want {
				continue
			}
			n++
			if n == rec.Occurrence {
				out[i] = original + line[len(bare):]
				found = true
				break
			}
		}
		if !found {
			missing = append(missing, rec)
		}
	}
	return out, missing
}

// getActiveSwapUnits queries systemd for all active swap units and returns their names.
// It returns a slice of unit names (e.g., "dev-disk-by\\x2ddiskseq-1\\x2dpart4.swap")
func getActiveSwapUnits(ctx context.Context) ([]string, error) {
	conn, err := dbus.NewSystemConnectionContext(ctx)
	if err != nil {
		return nil, ErrSystemdOperation.Wrap(err, "failed to connect to systemd")
	}
	defer conn.Close()

	// List all units of type swap
	units, err := conn.ListUnitsByPatternsContext(ctx, []string{"active"}, []string{"*.swap"})
	if err != nil {
		return nil, ErrSystemdOperation.Wrap(err, "failed to list swap units")
	}

	var swapUnits []string
	for _, unit := range units {
		swapUnits = append(swapUnits, unit.Name)
	}

	return swapUnits, nil
}

// maskSystemdSwapUnits masks all active systemd swap units to prevent auto-activation.
// This is necessary because systemd can auto-generate swap units for partitions with
// swap signatures, even if they're not listed in /etc/fstab. It returns the units
// it masked, and the link each mask replaced; units that were masked already are
// left out, also on error.
func maskSystemdSwapUnits(ctx context.Context) ([]string, map[string]string, error) {
	// Get all active swap units from systemd
	swapUnits, err := activeSwapUnitsFn(ctx)
	if err != nil {
		return nil, nil, err
	}

	var masked []string
	var replaced map[string]string
	// Collect errors that occur during masking
	var maskErrors []string

	// Mask each swap unit
	for _, unitName := range swapUnits {
		link, err := unitLinkFn(unitName)
		if err != nil {
			maskErrors = append(maskErrors, fmt.Sprintf("%s: %v", unitName, err))
			continue
		}
		if link == os.DevNull {
			continue // masked already
		}

		err = maskUnitFn(ctx, unitName)
		if err != nil {
			// Check if this is a genuine error or just "already masked"
			// systemd returns "Unit file is masked" error when trying to mask an already masked unit
			if strings.Contains(err.Error(), "masked") || strings.Contains(err.Error(), "File exists") {
				// Unit is already masked, safe to ignore
				continue
			}

			// This is a real error (permission issue, systemd connection failure, etc.)
			// Collect it but continue trying to mask other units
			maskErrors = append(maskErrors, fmt.Sprintf("%s: %v", unitName, err))
			continue
		}
		masked = append(masked, unitName)
		if link != "" {
			// MaskUnit forces, so it replaced a link an admin made to a unit file.
			if replaced == nil {
				replaced = map[string]string{}
			}
			replaced[unitName] = link
		}
	}

	// If we encountered any serious errors, return them
	if len(maskErrors) > 0 {
		return masked, replaced, ErrSystemdOperation.New("failed to mask some swap units: %s", strings.Join(maskErrors, "; "))
	}

	return masked, replaced, nil
}

// unitFileLink returns where name in systemdUnitDir links to, or "" when it is
// not a link or not there. MaskUnit masks by linking it to /dev/null.
func unitFileLink(name string) (string, error) {
	target, err := os.Readlink(filepath.Join(systemdUnitDir, name))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.EINVAL) {
			return "", nil // no such file, or not a link
		}
		return "", ErrFileInaccessible.Wrap(err, "failed to read %s", filepath.Join(systemdUnitDir, name))
	}
	return target, nil
}

// DisableSwap disables swap completely on the system and returns what it
// changed. It performs the following steps:
// 1. Masks systemd swap units to prevent auto-activation
// 2. Turns off all active swap (swapoff -a)
// 3. Comments out swap entries in /etc/fstab to prevent reactivation on boot
// 4. Reloads systemd daemon
//
// This ensures swap stays disabled even on systemd-based systems that auto-detect
// swap partitions by their filesystem signature. On error, the returned
// SwapChanges holds what was changed before the failure, so RestoreSwap can
// still undo it.
func DisableSwap(ctx context.Context) (SwapChanges, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	var changes SwapChanges

	// Step 1: Mask systemd swap units to prevent auto-activation
	// This prevents systemd from reactivating swap partitions it detects
	masked, replaced, err := maskSystemdSwapUnits(ctx)
	changes.MaskedUnits, changes.ReplacedLinks = masked, replaced
	if err != nil {
		return changes, ErrSystemdOperation.Wrap(err, "failed to mask systemd swap units")
	}

	// Step 2: Turn off all active swap
	if err := swapOffAll(&changes); err != nil {
		return changes, err
	}

	// Step 3: Comment out swap entries in /etc/fstab
	if written, err := rewriteFstab(func(lines []string) []string {
		var commented []FstabLine
		lines, commented = commentOutSwapLines(lines)
		changes.FstabLines = commented
		return lines
	}); err != nil {
		if !written {
			changes.FstabLines = nil
		}
		return changes, err
	}

	// Step 4: Reload systemd to pick up changes
	if err := daemonReloadFn(ctx); err != nil {
		return changes, ErrSystemdOperation.Wrap(err, "failed to reload systemd daemon")
	}

	return changes, nil
}

// RestoreSwap undoes what DisableSwap recorded in changes: it uncomments the
// fstab lines it commented out, unmasks the units it masked (putting back any
// link a mask replaced), reloads systemd and turns back on the swaps it turned
// off, with their priority. Swap sources DisableSwap didn't change are left as
// they are.
//
// An item that can't be restored doesn't stop the others. The returned error
// joins one error per item left unrestored; a swap whose device is gone is
// ErrSwapDeviceNotFound.
func RestoreSwap(ctx context.Context, changes SwapChanges) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	var errs []error
	var missing []FstabLine
	written, err := rewriteFstab(func(lines []string) []string {
		var out []string
		out, missing = uncommentFstabLines(lines, changes.FstabLines)
		return out
	})
	if err != nil {
		errs = append(errs, err)
	}
	for _, line := range missing {
		errs = append(errs, errorx.IllegalState.New("%s no longer has the line this run commented out: %q", fstabFile, line.Original))
	}

	unmasked := false
	for _, unit := range changes.MaskedUnits {
		if err := unmaskUnitFn(ctx, unit); err != nil {
			errs = append(errs, ErrSystemdOperation.Wrap(err, "failed to unmask %s", unit))
			continue
		}
		unmasked = true
		if target, ok := changes.ReplacedLinks[unit]; ok {
			link := filepath.Join(systemdUnitDir, unit)
			if err := symlinkFn(target, link); err != nil {
				errs = append(errs, ErrSystemdOperation.Wrap(err, "failed to put back the link %s -> %s", link, target))
			}
		}
	}

	if written || unmasked {
		if err := daemonReloadFn(ctx); err != nil {
			errs = append(errs, ErrSystemdOperation.Wrap(err, "failed to reload systemd daemon"))
		}
	}

	for _, swap := range changes.SwapsOff {
		if err := swapOnRecorded(swap); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// swapOnRecorded turns a recorded swap back on with its priority. A swap that
// is already on counts as restored. A device that is gone (ENOENT) is
// ErrSwapDeviceNotFound.
func swapOnRecorded(swap ActiveSwap) error {
	err := swapOnFn(swap.Path, uintptr(swapOnFlags(swap.Priority)))
	if errors.Is(err, syscall.EBUSY) {
		if active, perr := parseProcSwaps(); perr == nil && isActiveSwap(swap.Path, active) {
			return nil // already on
		}
	}
	if errors.Is(err, syscall.ENOENT) {
		return ErrSwapDeviceNotFound.Wrap(err, "%s: swapon failed, no such file", swap.Path).
			WithProperty(PathProperty, swap.Path)
	}
	return handleSyscallErr(err, swap.Path, "swapon")
}

// SwapInUse reports whether DisableSwap would change anything on this host: an
// active swap, an uncommented swap entry in /etc/fstab, or an active systemd
// swap unit.
func SwapInUse() (bool, error) {
	active, err := parseProcSwaps()
	if err != nil {
		return false, err
	}
	if len(active) > 0 {
		return true, nil
	}

	fstab, err := parseFstabSwaps()
	if err != nil {
		return false, err
	}
	if len(fstab) > 0 {
		return true, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	units, err := activeSwapUnitsFn(ctx)
	if err != nil {
		return false, err
	}
	return len(units) > 0, nil
}
