//go:build windows && (amd64 || arm64)

package wasapi

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// noticed is how much later than it could a Read may see that something changed.
const noticed = 250 * time.Millisecond

// silentClient is a started Client that gets hr from every GetBuffer, with periods of 10
// ms and a buffer of 2 s. Make it inside the synctest bubble that reads from it.
func silentClient(hr hresult, state uint32, stateErr error) *Client {
	c := &Client{closing: make(chan struct{}), lastPacket: time.Now()}
	c.granted(Negotiated{Rate: 48000, Channels: 1, Bits: 16}, 100_000, 96000)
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
		{"active but silent", hrBufferEmpty, deviceStateActive, nil, ErrStalled, "", 5 * time.Second},
		{"GetState fails", hrBufferEmpty, 0, &hresultError{HR: hrNotInitialized}, ErrStalled, "", 5 * time.Second},
		{"GetState finds the endpoint invalidated", hrBufferEmpty, 0, &hresultError{HR: hrDeviceInvalidated}, ErrDeviceGone, "", time.Second},
		{"BUFFER_ERROR every time", hrBufferError, deviceStateActive, nil, ErrStalled, "AUDCLNT_E_BUFFER_ERROR (0x88890018)", 5 * time.Second},
	}
	for _, tt := range tests {
		for _, started := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, started %v", tt.name, started), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					c := silentClient(tt.hr, tt.state, tt.stateErr)
					if !started {
						c.lastPacket = time.Time{}
					}
					begin := time.Now()
					n, _, err := c.Read(make([]byte, 8))
					if n != 0 || !errors.Is(err, tt.want) || !strings.Contains(err.Error(), tt.text) {
						t.Errorf("Read = (%d, %v), want %v with %q", n, err, tt.want, tt.text)
					}
					if took := time.Since(begin); took < tt.after || took > tt.after+noticed {
						t.Errorf("Read ended after %v, want %v and at most %v more", took, tt.after, noticed)
					}
				})
			})
		}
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
					if time.Since(start) < time.Second {
						return capturePacket{}, hrBufferEmpty
					}
					return capturePacket{data: pcm16(4, 1), frames: 4}, tt.hr
				}
				if n, _, err := c.Read(make([]byte, 8)); !errors.Is(err, tt.want) || (n == 4) != (tt.want == nil) {
					t.Errorf("Read = (%d, %v), want %v", n, err, tt.want)
				}
				if took := time.Since(start); took > time.Second+noticed {
					t.Errorf("Read ended after %v, want at most %v", took, time.Second+noticed)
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
			if n, lost, err := c.Read(make([]byte, 8)); n != 4 || lost != 0 || err != nil {
				t.Fatalf("Read %d = (%d, %d, %v), want (4, 0, nil)", i, n, lost, err)
			}
			if late := time.Since(due); late > noticed {
				t.Errorf("Read %d returned %v after its packet came, want at most %v", i, late, noticed)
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

func TestReadAfterCloseMakesNoCall(t *testing.T) {
	// Close has released the COM objects that GetBuffer and GetState use.
	c := silentClient(hrBufferEmpty, deviceStateActive, nil)
	c.getPacketFn = func() (capturePacket, hresult) {
		t.Error("GetBuffer after Close")
		return capturePacket{}, hrDeviceInvalidated
	}
	for range 2 {
		if err := c.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}
	if n, _, err := c.Read(make([]byte, 8)); n != 0 || !errors.Is(err, ErrClosed) {
		t.Errorf("Read = (%d, %v), want ErrClosed", n, err)
	}
}

func TestReadThatWakesAsItIsClosedMakesNoCall(t *testing.T) {
	// The first wait ends at the instant of Close, so in some of the rounds Read gets the
	// lock second: it may not go on with objects that Close has released.
	for range 200 {
		synctest.Test(t, func(t *testing.T) {
			c := silentClient(hrBufferEmpty, deviceStateActive, nil)
			c.getPacketFn = func() (capturePacket, hresult) { // under the lock
				if c.closed {
					t.Error("GetBuffer after Close")
				}
				return capturePacket{}, hrBufferEmpty
			}
			done := make(chan error, 1)
			go func() { _, _, err := c.Read(make([]byte, 8)); done <- err }()
			time.Sleep(pollWait(c.period, c.longestWait, 0))
			if err := c.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if err := <-done; !errors.Is(err, ErrClosed) {
				t.Errorf("Read = %v, want ErrClosed", err)
			}
		})
	}
}

// deliver makes c hand out a packet of 4 frames every period, the first after half of
// one, and returns the counts of packets taken and of calls. With again it hands out each
// packet once more, half a period later, as some drivers do.
func deliver(c *Client, again bool) (taken, polls *int) {
	taken, polls = new(int), new(int)
	start := time.Now()
	var last time.Time
	c.getPacketFn = func() (capturePacket, hresult) {
		*polls++
		pkt := capturePacket{data: pcm16(4, 1), frames: 4}
		switch {
		case time.Since(start) >= time.Duration(*taken)*c.period+c.period/2:
			*taken++
			last = time.Now()
		case again && !last.IsZero() && time.Since(last) >= c.period/2:
			last = time.Time{}
		default:
			return capturePacket{}, hrBufferEmpty
		}
		pkt.devPos = uint64(*taken) * 4
		return pkt, sOK
	}
	return taken, polls
}

func TestReadPollsWhenAPacketIsDue(t *testing.T) {
	const ms = time.Millisecond
	for _, tt := range []struct {
		period time.Duration
		again  bool
		latest time.Duration // that of the second packet, as the first poll follows Start and not a packet
	}{
		{3 * ms, false, 1 * ms},
		{10 * ms, false, 5 * ms / 2},
		{10 * ms, true, 5 * ms / 2},
		{40 * ms, false, 10 * ms},
	} {
		t.Run(fmt.Sprintf("%v, again %v", tt.period, tt.again), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := silentClient(hrBufferEmpty, deviceStateActive, nil)
				c.period = tt.period
				start := time.Now()
				taken, polls := deliver(c, tt.again)
				var late time.Duration
				for range 1000 {
					if n, _, err := c.Read(make([]byte, 8)); n != 4 || err != nil {
						t.Fatalf("Read = (%d, %v), want 4 frames", n, err)
					}
					if *taken > 1 { // the wait for the first one starts from Start
						late = max(late, time.Since(start)-time.Duration(*taken-1)*tt.period-tt.period/2)
					}
					time.Sleep(tt.period / 4) // the consumer works on it
				}
				if late > tt.latest {
					t.Errorf("a packet waited %v, want at most %v", late, tt.latest)
				}
				if *polls > 5**taken {
					t.Errorf("%d calls of GetBuffer for %d packets", *polls, *taken)
				}
			})
		})
	}
}

func TestReadCatchesUp(t *testing.T) {
	// A consumer that was held up finds many packets and must get them without a wait, or
	// the buffer, which is still nearly full, overflows at the next hold-up.
	synctest.Test(t, func(t *testing.T) {
		c := silentClient(hrBufferEmpty, deviceStateActive, nil)
		taken, _ := deliver(c, false)
		time.Sleep(1500 * time.Millisecond)
		start := time.Now()
		for range 150 {
			if n, _, err := c.Read(make([]byte, 8)); n != 4 || err != nil {
				t.Fatalf("Read = (%d, %v), want 4 frames", n, err)
			}
		}
		if took := time.Since(start); took != 0 || *taken != 150 {
			t.Errorf("%d packets read in %v, want the 150 that waited at once", *taken, took)
		}
	})
}

func TestReadSkipsOldPacketsQuickly(t *testing.T) {
	// The driver hands out 2 s of packets once more, and new audio fills its buffer
	// meanwhile.
	synctest.Test(t, func(t *testing.T) {
		c := silentClient(hrBufferEmpty, deviceStateActive, nil)
		calls := 0
		c.getPacketFn = func() (capturePacket, hresult) {
			calls++
			return capturePacket{devPos: uint64(4 * max(calls-201, min(calls, 2))), data: pcm16(4, 1), frames: 4}, sOK
		}
		start := time.Now()
		for range 3 {
			if n, _, err := c.Read(make([]byte, 8)); n != 4 || err != nil {
				t.Fatalf("Read = (%d, %v) after %d packets, want 4 frames", n, err, calls)
			}
		}
		if took := time.Since(start); calls != 204 || took > 500*time.Millisecond {
			t.Errorf("%d packets in %v, want 204 long before the buffer is full", calls, took)
		}
	})
}

func TestReadPollsTwicePerBuffer(t *testing.T) {
	// The endpoint was silent for a while, or the consumer away, and the buffer is short:
	// when audio goes on it must not fill up before the next poll.
	for resumes := 4000 * time.Millisecond; resumes < 4022*time.Millisecond; resumes += time.Millisecond {
		synctest.Test(t, func(t *testing.T) {
			c := silentClient(hrBufferEmpty, deviceStateActive, nil)
			c.granted(c.neg, 100_000, 1024) // 21.3 ms
			start := time.Now()
			c.getPacketFn = func() (capturePacket, hresult) {
				if time.Since(start) < resumes {
					return capturePacket{}, hrBufferEmpty
				}
				return capturePacket{data: pcm16(4, 1), frames: 4}, sOK
			}
			if n, _, err := c.Read(make([]byte, 8)); n != 4 || err != nil {
				t.Fatalf("Read = (%d, %v), want 4 frames", n, err)
			}
			if late := time.Since(start) - resumes; late > 11*time.Millisecond {
				t.Errorf("the packet waited %v, want at most half the buffer", late)
			}
		})
	}
}

func TestReadNeverSpins(t *testing.T) {
	// Whatever the driver says its buffer is, and whatever it hands out, there is a wait
	// between two calls.
	for _, tt := range []struct {
		name string
		hr   hresult // with a packet that was delivered before when it is sOK
	}{
		{"nothing comes", hrBufferEmpty},
		{"the same packet for good", sOK},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := silentClient(hrBufferEmpty, deviceStateActive, nil)
				c.granted(c.neg, 100_000, 0)
				c.havePos, c.posLive, c.nextPos = true, true, 4
				polls := 0
				c.getPacketFn = func() (capturePacket, hresult) {
					polls++
					if polls > 5001 {
						t.Fatal("more than one call of GetBuffer per ms")
					}
					if tt.hr != sOK {
						return capturePacket{}, tt.hr
					}
					return capturePacket{data: pcm16(4, 1), frames: 4}, sOK
				}
				if _, _, err := c.Read(make([]byte, 8)); !errors.Is(err, ErrStalled) {
					t.Errorf("Read = %v, want ErrStalled", err)
				}
			})
		})
	}
}
