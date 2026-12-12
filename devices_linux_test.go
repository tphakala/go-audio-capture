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

// TestDevicesWithoutProcCards separates a host with nothing to capture from,
// which has zero devices, from one whose ALSA procfs is missing or hidden while
// its capture nodes are there, where an empty list would claim that a present
// card does not exist.
func TestDevicesWithoutProcCards(t *testing.T) {
	tests := []struct {
		name       string
		masked     bool     // /proc/asound exists, but holds no "cards"
		nodes      []string // entries in /dev/snd; none means no /dev/snd
		unlistable bool     // /dev/snd exists, but cannot be read as a directory
		wantErr    bool
	}{
		{name: "no ALSA"},
		{name: "container without sound devices", masked: true},
		{name: "container with a playback card", masked: true, nodes: []string{"controlC0", "pcmC0D0p"}},
		{name: "container with a capture card", masked: true, nodes: []string{"controlC0", "pcmC0D0c"}, wantErr: true},
		{name: "kernel without ALSA procfs", nodes: []string{"pcmC1D0c"}, wantErr: true},
		{name: "dev/snd cannot be listed", unlistable: true, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			proc := absentSysRoot(t)
			if tt.masked {
				proc = t.TempDir()
			}
			setRoots(t, proc, absentSysRoot(t))
			devSndRoot = filepath.Join(devSndRoot, "snd")
			for _, n := range tt.nodes {
				writeFile(t, filepath.Join(devSndRoot, n), "")
			}
			if tt.unlistable {
				writeFile(t, devSndRoot, "")
			}

			devs, err := Devices()
			if tt.wantErr {
				if !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("Devices() = %v, %v; want the error of reading cards", devs, err)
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

// TestDevicesWithNoCards covers a host whose sound subsystem is loaded but has no
// card: the kernel then writes a placeholder line into "cards".
func TestDevicesWithNoCards(t *testing.T) {
	proc := t.TempDir()
	writeFile(t, filepath.Join(proc, "cards"), "--- no soundcards ---\n")
	setRoots(t, proc, absentSysRoot(t))

	devs, err := Devices()
	if err != nil || len(devs) != 0 {
		t.Errorf("Devices() = %v, %v; want an empty list and no error", devs, err)
	}
}

// TestDevicesUnreadableCardsIsError checks that a "cards" file that exists but
// cannot be read is never taken for zero devices, even with no capture node to
// contradict it. A directory in its place fails the read for root too.
func TestDevicesUnreadableCardsIsError(t *testing.T) {
	proc := t.TempDir()
	mkdirAll(t, filepath.Join(proc, "cards"))
	setRoots(t, proc, absentSysRoot(t))

	devs, err := Devices()
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Devices() = %v, %v; want the read error", devs, err)
	}
}

// TestDeviceIDWithoutALSAIsNotFound checks that a persisted id on a host with no
// ALSA reads as a device that is not attached, for both id forms and from Open.
func TestDeviceIDWithoutALSAIsNotFound(t *testing.T) {
	setRoots(t, absentSysRoot(t), absentSysRoot(t))
	check := func(call string, err error) {
		t.Helper()
		if _, ok := errors.AsType[*DeviceNotFoundError](err); !ok || !errors.Is(err, ErrDeviceGone) {
			t.Errorf("%s err = %v, want *DeviceNotFoundError unwrapping to ErrDeviceGone", call, err)
		}
	}
	_, err := Resolve(wantSerialID)
	check("Resolve(stable id)", err)
	_, err = Resolve(hwAddrCard1)
	check("Resolve(numeric id)", err)
	_, err = Open(Config{Device: wantSerialID, Rate: 48000, Channels: 1, Format: FormatS16LE})
	check("Open(stable id)", err)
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
