//go:build windows && (amd64 || arm64)

package wasapi

import (
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const testPeriod = 10 * time.Millisecond

// silentClient is a Client that gets hr from every GetBuffer. Make it inside the
// synctest bubble that reads from it.
func silentClient(hr hresult, state uint32, stateErr error) *Client {
	c := &Client{neg: Negotiated{Channels: 1, Bits: 16}, period: testPeriod, closing: make(chan struct{}), lastPacket: time.Now()}
	c.getPacketFn = func() (capturePacket, hresult) { return capturePacket{}, hr }
	c.releaseFn = func(uint32) {}
	c.stateFn = func() (uint32, error) { return state, stateErr }
	return c
}

func TestReadWithoutFrames(t *testing.T) {
	const notPresent = 0x4
	tests := []struct {
		name     string
		hr       hresult
		state    uint32
		stateErr error
		want     error
		text     string
		after    time.Duration
	}{
		{"endpoint gone", hrBufferEmpty, notPresent, nil, ErrDeviceGone, "0x4", time.Second},
		{"active but silent", hrBufferEmpty, deviceStateActive, nil, ErrStalled, "", stallBound},
		{"GetState fails", hrBufferEmpty, 0, &hresultError{HR: hrNotInitialized}, ErrStalled, "", stallBound},
		{"GetState finds the endpoint invalidated", hrBufferEmpty, 0, &hresultError{HR: hrDeviceInvalidated}, ErrDeviceGone, "", time.Second},
		{"BUFFER_ERROR every time", hrBufferError, deviceStateActive, nil, ErrStalled, "AUDCLNT_E_BUFFER_ERROR (0x88890018)", stallBound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				n, _, err := silentClient(tt.hr, tt.state, tt.stateErr).Read(make([]byte, 8))
				if n != 0 || !errors.Is(err, tt.want) || !strings.Contains(err.Error(), tt.text) {
					t.Errorf("Read = (%d, %v), want %v with %q", n, err, tt.want, tt.text)
				}
				if took := time.Since(start); took < tt.after || took > tt.after+maxPoll {
					t.Errorf("Read ended after %v, want %v and at most one poll more", took, tt.after)
				}
			})
		})
	}
}

func TestReadAsksForAPacketBeforeTheState(t *testing.T) {
	const disabled = 0x2
	for _, tt := range []struct {
		name  string
		hr    hresult
		state uint32
		want  error
	}{
		{"a disabled endpoint can go on delivering", sOK, disabled, nil},
		{"an unplug the endpoint state does not show yet", hrResourcesInvalidated, deviceStateActive, ErrDeviceGone},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := silentClient(hrBufferEmpty, tt.state, nil)
				start := time.Now()
				c.getPacketFn = func() (capturePacket, hresult) {
					if time.Since(start) < silenceStep {
						return capturePacket{}, hrBufferEmpty
					}
					return capturePacket{data: pcm16(4, 1), frames: 4}, tt.hr
				}
				if n, _, err := c.Read(make([]byte, 8)); !errors.Is(err, tt.want) || (n == 4) != (tt.want == nil) {
					t.Errorf("Read = (%d, %v), want %v", n, err, tt.want)
				}
			})
		})
	}
}

func TestReadStallBoundIsPerRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := silentClient(hrBufferEmpty, deviceStateActive, nil)
		var pos uint64
		var due time.Time
		asleep := time.Hour
		c.getPacketFn = func() (capturePacket, hresult) {
			if pos == 8 && asleep > 0 && time.Until(due) < 2*time.Second {
				time.Sleep(asleep) // the clock jumps while Read is at work
				due, asleep = due.Add(asleep), 0
			}
			if time.Now().Before(due) {
				return capturePacket{}, hrBufferEmpty
			}
			pos += 4
			return capturePacket{data: pcm16(4, 1), frames: 4, devPos: pos}, sOK
		}
		for i := range 4 {
			due = time.Now().Add(3500 * time.Millisecond)
			if n, disc, err := c.Read(make([]byte, 8)); n != 4 || disc || err != nil {
				t.Fatalf("Read %d = (%d, %v, %v), want (4, false, nil)", i, n, disc, err)
			}
			if late := time.Since(due); late > maxPoll {
				t.Errorf("Read %d returned %v after its packet came, want at most %v", i, late, maxPoll)
			}
			time.Sleep(time.Minute)
		}
	})
}

func TestCloseWakesWaitingRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := silentClient(hrBufferEmpty, deviceStateActive, nil)
		done := make(chan error, 1)
		go func() { _, _, err := c.Read(make([]byte, 8)); done <- err }()
		time.Sleep(time.Second + time.Millisecond)
		synctest.Wait()
		start := time.Now()
		if err := c.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := <-done; !errors.Is(err, ErrClosed) {
			t.Errorf("Read = %v, want ErrClosed", err)
		}
		if took := time.Since(start); took != 0 {
			t.Errorf("Read returned %v after Close, want at once", took)
		}
	})
}

func TestReadPollsWhenAPacketIsDue(t *testing.T) {
	for _, period := range []time.Duration{3 * time.Millisecond, testPeriod, 4 * testPeriod} {
		t.Run(period.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := silentClient(hrBufferEmpty, deviceStateActive, nil)
				c.period = period
				start, taken, polls := time.Now(), 0, 0
				c.getPacketFn = func() (capturePacket, hresult) {
					polls++
					if time.Since(start) < time.Duration(taken)*period+period/2 {
						return capturePacket{}, hrBufferEmpty
					}
					taken++
					return capturePacket{data: pcm16(4, 1), frames: 4, devPos: uint64(taken) * 4}, sOK
				}
				var late time.Duration
				for range 1000 {
					if _, _, err := c.Read(make([]byte, 8)); err != nil {
						t.Fatal(err)
					}
					if taken > 1 { // the wait for the first one starts from Start
						late = max(late, time.Since(start)-time.Duration(taken-1)*period-period/2)
					}
				}
				if most := max(period/4, 2*minPoll); late > most {
					t.Errorf("a packet waited %v, want at most %v", late, most)
				}
				if polls > 4*taken {
					t.Errorf("%d calls of GetBuffer for %d packets", polls, taken)
				}
			})
		})
	}
}
