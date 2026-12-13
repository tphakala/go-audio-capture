//go:build linux

package capture

import (
	"testing"

	"golang.org/x/sys/unix"
)

// TestStreamReadSteadyPath pins the steady-state Stream.Read path (success, no
// xrun): it allocates nothing and asks STATUS only once, at the first Read. A
// Read that recovers from an overrun asks it twice more (breakPoint on the stopped
// stream, then countLost), and the queue estimate reuses countLost's.
func TestStreamReadSteadyPath(t *testing.T) {
	var readErr error
	fp := &fakePCM{readFn: func() (int, error) {
		if err := readErr; err != nil {
			readErr = nil
			return 0, err
		}
		return 256, nil
	}}
	restore := swapOpenPCM(fp)
	defer restore()

	s, err := Open(Config{Device: hwAddrCard1, Rate: 48000, Channels: 2, Format: FormatS16LE})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()

	buf := make([]byte, 256*s.frameBytes)
	allocs := testing.AllocsPerRun(1000, func() {
		// Assert the frame count too: a regression that trips the
		// frames == 0 early return in Read would do no work and allocate
		// nothing, silently passing an n-blind check.
		if n, err := s.Read(buf); err != nil || n != 256 {
			t.Fatalf("Read = (%d, %v)", n, err)
		}
	})
	if allocs != 0 {
		t.Errorf("Stream.Read allocs/op = %v, want 0", allocs)
	}
	if fp.statuses != 1 {
		t.Errorf("STATUS issued %d times over 1001 reads, want once", fp.statuses)
	}
	readErr = unix.EPIPE
	if n, err := s.Read(buf); err != nil || n != 256 {
		t.Fatalf("Read after an overrun = (%d, %v)", n, err)
	}
	if fp.statuses != 3 {
		t.Errorf("STATUS issued %d times after a Read that recovered, want 3", fp.statuses)
	}
}
