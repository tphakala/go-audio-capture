//go:build linux

package capture

import (
	"errors"
	"io/fs"
	"path/filepath"
	"testing"
)

func TestDevicesFromFixture(t *testing.T) {
	// The committed /proc fixture is paired with an absent sysfs root, so this
	// exercises the identity-less fallback path: ids stay hw:N,D and say so.
	got, err := devicesFrom(filepath.Join("testdata", "proc_asound"), absentSysRoot(t))
	if err != nil {
		t.Fatalf("devicesFrom: %v", err)
	}
	// card2 is playback-only (pcm0p), so it must not appear. Results are
	// ordered by card then device, with the card longname as the Name.
	want := []DeviceInfo{
		{ID: hwAddrCard0, Card: 0, Device: 0, Name: "HDA Intel PCH", HWAddr: hwAddrCard0},
		{ID: hwAddrCard1, Card: 1, Device: 0, Name: "C-Media USB Audio Device", HWAddr: hwAddrCard1},
	}
	if len(got) != len(want) {
		t.Fatalf("devicesFrom returned %d devices, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("device[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// TestDevicesWithoutProcCards separates a host with no ALSA, which has zero
// capture devices, from a host whose ALSA procfs is missing or hidden, where an
// empty list would claim that a present card does not exist.
func TestDevicesWithoutProcCards(t *testing.T) {
	tests := []struct {
		name    string
		procDir bool     // /proc/asound exists, but holds no "cards"
		nodes   []string // entries in /dev/snd
		wantErr bool
	}{
		{name: "no ALSA"},
		{name: "no ALSA procfs, capture node present", nodes: []string{"controlC0", "pcmC0D0c"}, wantErr: true},
		{name: "no ALSA procfs, playback only", nodes: []string{"controlC0", "pcmC0D0p"}},
		{name: "proc masked by the container runtime", procDir: true, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			proc := absentSysRoot(t)
			if tt.procDir {
				proc = t.TempDir()
			}
			setRoots(t, proc, absentSysRoot(t))
			for _, n := range tt.nodes {
				writeFile(t, filepath.Join(devSndRoot, n), "")
			}

			devs, err := Devices()
			if tt.wantErr {
				if !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("Devices() = %v, %v; want an error wrapping fs.ErrNotExist", devs, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Devices: %v", err)
			}
			if devs == nil || len(devs) != 0 {
				t.Errorf("Devices() = %#v, want an empty, non-nil list", devs)
			}
		})
	}
}

// TestResolveWithoutALSAIsNotFound checks that a persisted id on a host with no
// ALSA reads as a device that is not attached, for both id forms.
func TestResolveWithoutALSAIsNotFound(t *testing.T) {
	setRoots(t, absentSysRoot(t), absentSysRoot(t))
	for _, id := range []string{wantSerialID, hwAddrCard1} {
		_, err := Resolve(id)
		if _, ok := errors.AsType[*DeviceNotFoundError](err); !ok || !errors.Is(err, ErrDeviceGone) {
			t.Errorf("Resolve(%q) err = %v, want *DeviceNotFoundError unwrapping to ErrDeviceGone", id, err)
		}
	}
}

func TestParseCards(t *testing.T) {
	data := []byte(" 0 [PCH            ]: HDA-Intel - HDA Intel PCH\n" +
		"                      HDA Intel PCH at 0xf7e40000 irq 145\n" +
		" 1 [Device         ]: USB-Audio - C-Media USB Audio Device\n")
	names := parseCards(data)
	if names[0] != "HDA Intel PCH" {
		t.Errorf("card 0 name = %q, want %q", names[0], "HDA Intel PCH")
	}
	if names[1] != "C-Media USB Audio Device" {
		t.Errorf("card 1 name = %q, want %q", names[1], "C-Media USB Audio Device")
	}
	if len(names) != 2 {
		t.Errorf("parseCards found %d cards, want 2", len(names))
	}
}
