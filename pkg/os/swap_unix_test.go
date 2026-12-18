// SPDX-License-Identifier: Apache-2.0

//go:build linux

package os

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"testing"

	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/require"
)

func Test_Swap_ParseProcSwaps_Normal(t *testing.T) {
	tmp, err := os.CreateTemp("", "swaps")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		err := os.Remove(tmp.Name())
		if err != nil {
			t.Errorf("failed to remove temp file: %v", err)
		}
	}()
	swapsFileOrig := swapsFile
	defer func() { swapsFile = swapsFileOrig }()
	swapsFile = tmp.Name()

	content := "Filename\tType\tSize\tUsed\tPriority\n/dev/vda1 partition 12345 0 -2\n/swapfile file 12345 0 -3\n"
	if _, err := tmp.WriteString(content); err != nil {
		t.Fatal(err)
	}
	require.NoError(t, tmp.Close())

	swaps, err := parseProcSwaps()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(swaps) != 2 || swaps[0] != "/dev/vda1" || swaps[1] != "/swapfile" {
		t.Errorf("unexpected swaps: %v", swaps)
	}
}

func Test_Swap_ParseProcSwaps_EmptyFile(t *testing.T) {
	tmp, err := os.CreateTemp("", "swaps")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		err := os.Remove(tmp.Name())
		if err != nil {
			t.Errorf("failed to remove temp file: %v", err)
		}
	}()
	swapsFileOrig := swapsFile
	defer func() { swapsFile = swapsFileOrig }()
	swapsFile = tmp.Name()

	require.NoError(t, tmp.Close())
	swaps, err := parseProcSwaps()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(swaps) != 0 {
		t.Errorf("expected empty swaps, got: %v", swaps)
	}
}

func Test_Swap_ParseProcSwaps_FileNotFound(t *testing.T) {
	swapsFileOrig := swapsFile
	defer func() { swapsFile = swapsFileOrig }()
	swapsFile = "/tmp/nonexistent_swaps_file"

	_, err := parseProcSwaps()
	if err == nil {
		t.Errorf("expected error for missing file, got nil")
	}
}

func Test_Swap_ParseFstabSwaps_Normal(t *testing.T) {
	f := makeTestSwapFile(t)
	defer func() {
		_ = os.Remove(f.Name())
	}()
	swapFile := f.Name()

	// Create a second test swap file for testing
	f2 := makeTestSwapFile(t)
	defer func() {
		_ = os.Remove(f2.Name())
	}()
	swapFile2 := f2.Name()

	tmp, err := os.CreateTemp("", "fstab")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		err := os.Remove(tmp.Name())
		if err != nil {
			t.Errorf("failed to remove temp file: %v", err)
		}
	}()
	fstabFileOrig := fstabFile
	defer func() { fstabFile = fstabFileOrig }()
	fstabFile = tmp.Name()

	content := fmt.Sprintf(`
# comment line
%s   none   swap   sw   0   0
/dev/vda2   /mnt   ext4   defaults   0   0
%s    none   swap   sw   0   0
`, swapFile2, swapFile)
	if _, err := tmp.WriteString(content); err != nil {
		t.Fatal(err)
	}
	require.NoError(t, tmp.Close())

	swaps, err := parseFstabSwaps()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(swaps) != 2 || swaps[0] != swapFile2 || swaps[1] != swapFile {
		t.Errorf("unexpected swaps: %v", swaps)
	}
}

func Test_Swap_ParseFstabSwaps_EmptyFile(t *testing.T) {
	tmp, err := os.CreateTemp("", "fstab")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		err := os.Remove(tmp.Name())
		if err != nil {
			t.Errorf("failed to remove temp file: %v", err)
		}
	}()
	fstabFileOrig := fstabFile
	defer func() { fstabFile = fstabFileOrig }()
	fstabFile = tmp.Name()

	require.NoError(t, tmp.Close())
	swaps, err := parseFstabSwaps()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(swaps) != 0 {
		t.Errorf("expected empty swaps, got: %v", swaps)
	}
}

func Test_Swap_ParseFstabSwaps_FileNotFound(t *testing.T) {
	fstabFileOrig := fstabFile
	defer func() { fstabFile = fstabFileOrig }()
	fstabFile = "/tmp/nonexistent_fstab_file"

	swaps, err := parseFstabSwaps()
	if err != nil {
		t.Fatalf("expected nil error for missing file, got: %v", err)
	}
	if len(swaps) != 0 {
		t.Errorf("expected empty swaps, got: %v", swaps)
	}
}

func Test_Swap_ParseFstabSwaps_CommentAndShortLines(t *testing.T) {
	f := makeTestSwapFile(t)
	defer func() {
		_ = os.Remove(f.Name())
	}()
	swapFile := f.Name()

	tmp, err := os.CreateTemp("", "fstab")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		err := os.Remove(tmp.Name())
		if err != nil {
			t.Errorf("failed to remove temp file: %v", err)
		}
	}()
	fstabFileOrig := fstabFile
	defer func() { fstabFile = fstabFileOrig }()
	fstabFile = tmp.Name()

	content := fmt.Sprintf(`
# just a comment
not-enough-fields
%s none swap sw 0 0
`, swapFile)
	if _, err := tmp.WriteString(content); err != nil {
		t.Fatal(err)
	}
	require.NoError(t, tmp.Close())

	swaps, err := parseFstabSwaps()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(swaps) != 1 || swaps[0] != swapFile {
		t.Errorf("unexpected swaps: %v", swaps)
	}
}

func Test_Swap_IsActiveSwap(t *testing.T) {
	tests := []struct {
		spec        string
		activeSwaps []string
		want        bool
	}{
		{"/dev/vda1", []string{"/dev/vda1", "/swapfile"}, true},
		{"/swapfile", []string{"/dev/vda1", "/swapfile"}, true},
		{"/dev/vdb1", []string{"/dev/vda1", "/swapfile"}, false},
		{"", []string{}, false},
		{"/dev/vda1", []string{}, false},
	}

	for _, tt := range tests {
		got := isActiveSwap(tt.spec, tt.activeSwaps)
		if got != tt.want {
			t.Errorf("isActiveSwap(%q, %v) = %v, want %v", tt.spec, tt.activeSwaps, got, tt.want)
		}
	}
}

func Test_Swap_HandleSyscallErr(t *testing.T) {
	tests := []struct {
		name         string
		inputErr     error
		wantMsg      string
		wantType     *errorx.Type
		wantCodeProp int
	}{
		{
			name:         "EPERM",
			inputErr:     syscall.EPERM,
			wantMsg:      "not super user",
			wantType:     ErrSwapNotSuperUser,
			wantCodeProp: SWAP_EX_USAGE,
		},
		{
			name:         "ENOMEM",
			inputErr:     syscall.ENOMEM,
			wantMsg:      "cannot allocate memory",
			wantType:     ErrSwapOutOfMemory,
			wantCodeProp: SWAP_EX_ENOMEM,
		},
		{
			name:         "UnknownSyscall",
			inputErr:     syscall.Errno(123),
			wantMsg:      "unknown syscall error",
			wantType:     ErrSwapUnknownSyscall,
			wantCodeProp: SWAP_EX_FAILURE,
		},
		{
			name:         "NonSyscall",
			inputErr:     fmt.Errorf("other error"),
			wantMsg:      "non syscall error",
			wantType:     ErrNonSyscall,
			wantCodeProp: SWAP_EX_FAILURE,
		},
		{
			name:     "NilError",
			inputErr: nil,
			wantMsg:  "",
			wantType: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := "/dev/swap"
			err := handleSyscallErr(tt.inputErr, path, "swapon")
			if tt.inputErr == nil {
				require.Nil(t, err)
				return
			}
			require.Error(t, err)
			require.Contains(t, err.Error(), tt.wantMsg)
			if tt.wantType != nil {
				require.True(t, errorx.IsOfType(err, tt.wantType))
			}
			// Check PathProperty
			if tt.wantType != nil {
				pathProp, ok := errorx.ExtractProperty(err, PathProperty)
				require.True(t, ok)
				require.Equal(t, path, pathProp)
				codeProp, ok := errorx.ExtractProperty(err, SysErrorCodeProperty)
				require.True(t, ok)
				require.Equal(t, tt.wantCodeProp, codeProp)
			}
		})
	}
}

func Test_Swap_CommentOutSwapLines(t *testing.T) {
	swapLine := "UUID=123 none swap sw 0 0"
	tests := []struct {
		name     string
		input    []string
		expected []string
		changed  []FstabLine
	}{
		{
			name:     "valid swap line",
			input:    []string{"/dev/vda4 none swap sw 0 0"},
			expected: []string{"#/dev/vda4 none swap sw 0 0"},
			changed:  []FstabLine{{Original: "/dev/vda4 none swap sw 0 0", Occurrence: 1}},
		},
		{
			name:     "already commented",
			input:    []string{"#/dev/vda4 none swap sw 0 0"},
			expected: []string{"#/dev/vda4 none swap sw 0 0"},
		},
		{
			name:     "non-swap line, commented non-swap line and comment",
			input:    []string{"/dev/vda1 / ext4 defaults 0 0", "#/dev/vda1 / ext4 defaults 0 1", "# swap was on /dev/vda4 during installation"},
			expected: []string{"/dev/vda1 / ext4 defaults 0 0", "#/dev/vda1 / ext4 defaults 0 1", "# swap was on /dev/vda4 during installation"},
		},
		{
			name:     "swap with UUID among other lines",
			input:    []string{"# swap was on /dev/vda4 during installation", swapLine, "/dev/vda1 / ext4 defaults 0 1"},
			expected: []string{"# swap was on /dev/vda4 during installation", "#" + swapLine, "/dev/vda1 / ext4 defaults 0 1"},
			changed:  []FstabLine{{Original: swapLine, Occurrence: 1}},
		},
		{
			name:     "same text as a line already commented out",
			input:    []string{"#" + swapLine, swapLine},
			expected: []string{"#" + swapLine, "#" + swapLine},
			changed:  []FstabLine{{Original: swapLine, Occurrence: 2}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, changed := commentOutSwapLines(tt.input)
			require.Equal(t, tt.expected, out)
			require.Equal(t, tt.changed, changed)
		})
	}
}

func Test_Swap_UncommentFstabLines(t *testing.T) {
	swapLine := "/dev/vda4 none swap sw 0 0"
	tests := []struct {
		name     string
		input    []string
		recorded []FstabLine
		expected []string
		missing  []FstabLine
	}{
		{
			name:     "recorded line",
			input:    []string{"#" + swapLine},
			recorded: []FstabLine{{Original: swapLine, Occurrence: 1}},
			expected: []string{swapLine},
		},
		{
			name:     "lines that were not recorded stay commented",
			input:    []string{"#" + swapLine, "##" + swapLine, "# " + swapLine},
			expected: []string{"#" + swapLine, "##" + swapLine, "# " + swapLine},
		},
		{
			name:     "the recorded occurrence, not the first",
			input:    []string{"#" + swapLine, "#" + swapLine},
			recorded: []FstabLine{{Original: swapLine, Occurrence: 2}},
			expected: []string{"#" + swapLine, swapLine},
		},
		{
			name:     "a recorded line that is gone is reported",
			input:    []string{"/dev/vda1 / ext4 defaults 0 1"},
			recorded: []FstabLine{{Original: swapLine, Occurrence: 1}},
			expected: []string{"/dev/vda1 / ext4 defaults 0 1"},
			missing:  []FstabLine{{Original: swapLine, Occurrence: 1}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, missing := uncommentFstabLines(tt.input, tt.recorded)
			require.Equal(t, tt.expected, out)
			require.Equal(t, tt.missing, missing)
		})
	}
}

func Test_Swap_IsSwapEntry(t *testing.T) {
	tests := []struct {
		name     string
		line     string
		expected bool
	}{
		{
			name:     "valid swap entry",
			line:     "/dev/vda4 none swap sw 0 0",
			expected: true,
		},
		{
			name:     "valid swap with UUID",
			line:     "UUID=12345 none swap sw 0 0",
			expected: true,
		},
		{
			name:     "ext4 filesystem",
			line:     "/dev/vda1 / ext4 defaults 0 0",
			expected: false,
		},
		{
			name:     "comment",
			line:     "# this is a comment",
			expected: false,
		},
		{
			name:     "empty line",
			line:     "",
			expected: false,
		},
		{
			name:     "too few fields",
			line:     "/dev/vda4 none",
			expected: false,
		},
		{
			name:     "swap with extra options",
			line:     "/dev/vda4 none swap sw,pri=10 0 0",
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isSwapEntry(tt.line)
			require.Equal(t, tt.expected, result)
		})
	}
}

func sudo(cmd *exec.Cmd) *exec.Cmd {
	if os.Geteuid() == 0 {
		return cmd
	}

	// Prepend sudo to the command
	sudoCmd := exec.Command("sudo", append([]string{cmd.Path}, cmd.Args[1:]...)...)
	sudoCmd.Stdout = cmd.Stdout
	sudoCmd.Stderr = cmd.Stderr
	sudoCmd.Stdin = cmd.Stdin
	return sudoCmd
}

func makeTestSwapFile(t *testing.T) *os.File {
	h, err := os.UserHomeDir()
	require.NoError(t, err)

	// swapfile needs to be in ext4 or swapoff fails with "swapoff: /path: Invalid argument"
	f, err := os.CreateTemp(h, "swap-test-")
	require.NoError(t, err)

	swapFile := f.Name()

	out, err := exec.Command("dd", "if=/dev/zero", "of="+swapFile, "bs=1M", "count=16").CombinedOutput()
	require.NoError(t, err, "dd failed: %s", out)

	err = exec.Command("chmod", "0600", swapFile).Run()
	require.NoError(t, err, "chmod failed")

	out, err = exec.Command("/usr/sbin/mkswap", swapFile).CombinedOutput()
	require.NoError(t, err, "mkswap failed: %s", out)

	return f
}
