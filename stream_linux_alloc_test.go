//go:build linux

package capture

import (
	"testing"

	"golang.org/x/sys/unix"
)

// TestStreamReadSteadyPath pins the steady-state Stream.Read path (success, no
// xrun): it allocates nothing, also in a Read that ends a half window of the shortfall
// check, and asks STATUS at the first Read and once per half window. A Read that
// recovers from an overrun asks it twice (breakPoint on the stopped stream, then
// positionNow), and the queue estimate reuses the second.
func TestStreamReadSteadyPath(t *testing.T) {
	for _, tt := range []struct {
		name     string
		frames   int // per Read, of a consumer that keeps up
		statuses int // over 1001 Reads
	}{
		{"a period per Read", 960, 21},
		{"every Read ends a half window", 48000, 1001},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := withFakeClock(t)
			var readErr error
			fp := &fakePCM{readFn: func() (int, error) {
				if err := readErr; err != nil {
					readErr = nil
					return 0, err
				}
				c.now += nsIn(int64(tt.frames), 48000)
				return tt.frames, nil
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

			buf := make([]byte, tt.frames*s.frameBytes)
			allocs := testing.AllocsPerRun(1000, func() {
				// Assert the frame count too: a regression that trips the
				// frames == 0 early return in Read would do no work and allocate
				// nothing, silently passing an n-blind check.
				if n, err := s.Read(buf); err != nil || n != tt.frames {
					t.Fatalf("Read = (%d, %v)", n, err)
				}
			})
			if allocs != 0 {
				t.Errorf("Stream.Read allocs/op = %v, want 0", allocs)
			}
			if fp.statuses != tt.statuses {
				t.Errorf("STATUS issued %d times over 1001 reads, want %d", fp.statuses, tt.statuses)
			}
			readErr = unix.EPIPE
			if n, err := s.Read(buf); err != nil || n != tt.frames {
				t.Fatalf("Read after an overrun = (%d, %v)", n, err)
			}
			if got := fp.statuses - tt.statuses; got != 2 {
				t.Errorf("STATUS issued %d times by a Read that recovered, want 2", got)
			}
		})
	}
}
