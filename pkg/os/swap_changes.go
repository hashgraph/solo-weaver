// SPDX-License-Identifier: Apache-2.0

package os

// SwapChanges records what DisableSwap changed on the host, so RestoreSwap can
// undo exactly that and leave alone what was already off, commented out or
// masked before.
type SwapChanges struct {
	// SwapsOff lists the swaps DisableSwap turned off.
	SwapsOff []ActiveSwap
	// FstabLines lists the /etc/fstab lines DisableSwap commented out.
	FstabLines []FstabLine
	// MaskedUnits lists the systemd swap units DisableSwap masked.
	MaskedUnits []string
	// ReplacedLinks maps a masked unit to the link its mask replaced in
	// /etc/systemd/system (a unit an admin linked there), to be put back.
	ReplacedLinks map[string]string
}

// ActiveSwap is a swap listed in /proc/swaps.
type ActiveSwap struct {
	Path     string
	Priority int
}

// FstabLine is an /etc/fstab line as it was before DisableSwap commented it
// out. Occurrence counts the commented lines with the same text, from the top
// of the file, up to and including this one, so identical lines stay apart.
type FstabLine struct {
	Original   string
	Occurrence int
}

// IsEmpty reports whether DisableSwap changed nothing.
func (c SwapChanges) IsEmpty() bool {
	return len(c.SwapsOff) == 0 && len(c.FstabLines) == 0 && len(c.MaskedUnits) == 0
}
