//go:build windows && (amd64 || arm64)

package wasapi

import (
	"errors"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

const waitTimeout = uint32(windows.WAIT_TIMEOUT)

// fakeWaits stands in for the waitEvents and clockNow seams, so no test sleeps.
type fakeWaits struct {
	now   time.Time
	waits int
}

// useFakeWaits installs a fakeWaits: wait returns the result of the i'th wait and
// how far the clock moves meanwhile. A wait with any other timeout than a second
// fails the test: one without a limit would hang on a driver that stops signaling.
func useFakeWaits(t *testing.T, wait func(i int) (uint32, time.Duration)) *fakeWaits {
	t.Helper()
	prevWait, prevClock := waitEvents, clockNow
	t.Cleanup(func() { waitEvents, clockNow = prevWait, prevClock })
	f := &fakeWaits{now: time.Now()}
	clockNow = func() time.Time { return f.now }
	waitEvents = func(_ []windows.Handle, _ bool, ms uint32) (uint32, error) {
		if ms != 1000 {
			t.Errorf("wait with a timeout of %d ms, want 1000", ms)
		}
		w, took := wait(f.waits)
		f.now = f.now.Add(took)
		f.waits++
		return w, nil
	}
	return f
}

// timeoutAfterStep is a wait that times out after waitStep.
func timeoutAfterStep(int) (uint32, time.Duration) { return waitTimeout, waitStep }

// silentClient is a Client that gets hr from every GetBuffer.
func silentClient(hr hresult, state uint32, stateErr error) *Client {
	c := &Client{neg: Negotiated{Channels: 1, Bits: 16}}
	c.getPacketFn = func() (capturePacket, hresult) { return capturePacket{}, hr }
	c.stateFn = func() (uint32, error) { return state, stateErr }
	return c
}

// testEvents returns two manual-reset events for Client.events.
func testEvents(t *testing.T) [2]windows.Handle {
	t.Helper()
	var ev [2]windows.Handle
	for i := range ev {
		h, err := windows.CreateEvent(nil, 1, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = windows.CloseHandle(h) })
		ev[i] = h
	}
	return ev
}

// TestReadWithoutFrames pins how a Read that never gets a frame ends, and after
// how many waits: at once on an endpoint that is no longer active, and at the
// no-frames bound otherwise, whether the waits time out or events keep firing.
func TestReadWithoutFrames(t *testing.T) {
	event := func(int) (uint32, time.Duration) { return eventAudio, 10 * time.Millisecond }
	const notPresent = 0x4
	tests := []struct {
		name     string
		wait     func(int) (uint32, time.Duration)
		hr       hresult
		state    uint32
		stateErr error
		want     error
		text     string
		waits    int
	}{
		{"endpoint gone", timeoutAfterStep, hrBufferEmpty, notPresent, nil, ErrDeviceGone, "0x4", 1},
		{"active but silent", timeoutAfterStep, hrBufferEmpty, deviceStateActive, nil, ErrStalled, "", 5},
		{"GetState fails", timeoutAfterStep, hrBufferEmpty, 0, &hresultError{HR: hrNotInitialized}, ErrStalled, "", 5},
		{"GetState finds the endpoint invalidated", timeoutAfterStep, hrBufferEmpty, 0, &hresultError{HR: hrDeviceInvalidated}, ErrDeviceGone, "", 1},
		{"BUFFER_ERROR on every event", event, hrBufferError, deviceStateActive, nil, ErrStalled, "AUDCLNT_E_BUFFER_ERROR (0x88890018)", 500},
		{"BUFFER_ERROR on every event, endpoint gone", event, hrBufferError, notPresent, nil, ErrDeviceGone, "", 500},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := useFakeWaits(t, tt.wait)
			n, _, err := silentClient(tt.hr, tt.state, tt.stateErr).Read(make([]byte, 8))
			if n != 0 || !errors.Is(err, tt.want) || !strings.Contains(err.Error(), tt.text) {
				t.Errorf("Read = (%d, %v), want %v with %q", n, err, tt.want, tt.text)
			}
			if f.waits != tt.waits {
				t.Errorf("Read ended after %d waits, want %d", f.waits, tt.waits)
			}
		})
	}
}

// TestReadAfterTimeout pins that GetBuffer is asked before the endpoint state once a
// wait has timed out, and that its answer stands.
func TestReadAfterTimeout(t *testing.T) {
	const packet = 4 // frames, also how far the position moves per packet
	const disabled = 0x2
	tests := []struct {
		name  string
		hr    hresult // GetBuffer after the timeout; sOK delivers a packet
		state uint32
		want  error
	}{
		{"a disabled endpoint can go on delivering", sOK, disabled, nil},
		{"an unplug the endpoint state does not show yet", hrResourcesInvalidated, deviceStateActive, ErrDeviceGone},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := useFakeWaits(t, timeoutAfterStep)
			c := silentClient(hrBufferEmpty, tt.state, nil)
			c.releaseFn = func(uint32) {}
			calls := 0
			c.getPacketFn = func() (capturePacket, hresult) {
				calls++
				p := capturePacket{data: pcm16(packet, 1), frames: packet, devPos: uint64(calls/2) * packet}
				switch calls {
				case 1: // the packet that starts the stream
					return p, sOK
				case 2, 4: // each later Read has to wait once
					return capturePacket{}, hrBufferEmpty
				default:
					return p, tt.hr
				}
			}
			if n, _, err := c.Read(make([]byte, 2*packet)); n != packet || err != nil {
				t.Fatalf("first Read = (%d, %v), want (%d, nil)", n, err, packet)
			}
			n, _, err := c.Read(make([]byte, 2*packet))
			if !errors.Is(err, tt.want) || (n == packet) != (tt.want == nil) {
				t.Errorf("Read = (%d, %v), want %v", n, err, tt.want)
			}
			if f.waits != 1 {
				t.Errorf("Read ended after %d waits, want 1", f.waits)
			}
			if tt.want != nil {
				return
			}
			// The timeout belongs to the Read it ended a wait of: the next one has
			// not waited yet, so its first empty GetBuffer says nothing.
			if n, _, err := c.Read(make([]byte, 2*packet)); n != packet || err != nil {
				t.Errorf("next Read = (%d, %v), want (%d, nil)", n, err, packet)
			}
		})
	}
}

// TestReadUnannouncedBuffer pins which buffers count as audio when GetBuffer hands
// one out although no event announced it, as some drivers do: after a wait that
// timed out, only one whose device position has moved.
func TestReadUnannouncedBuffer(t *testing.T) {
	const packet = 4 // frames
	timeouts := func(int) uint32 { return waitTimeout }
	thenEvent := func(i int) uint32 {
		if i == 0 {
			return waitTimeout
		}
		return eventAudio
	}
	tests := []struct {
		name    string
		first   bool // whether a Read gets a packet before any wait
		wait    func(i int) uint32
		advance uint64 // how far the position moves per packet
		want    error
		disc    bool // the packet not delivered was audio
		waits   int
	}{
		{"no packet seen yet, position constant", false, timeouts, 0, ErrStalled, false, 5},
		{"stream goes silent, position constant", true, timeouts, 0, ErrStalled, false, 5},
		{"no packet seen yet, position moves with the second", false, timeouts, packet, nil, true, 2},
		{"event after a timeout, position constant", true, thenEvent, 0, nil, true, 2},
		{"no packet seen yet, event with the same position", false, thenEvent, 0, nil, false, 2},
		{"no packet seen yet, event with the next position", false, thenEvent, packet, nil, true, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ready := tt.first
			f := useFakeWaits(t, func(i int) (uint32, time.Duration) {
				ready = true
				return tt.wait(i), waitStep
			})
			c := silentClient(hrBufferEmpty, deviceStateActive, nil)
			var pos uint64
			handedOut, released := 0, 0
			c.getPacketFn = func() (capturePacket, hresult) {
				if !ready {
					return capturePacket{}, hrBufferEmpty
				}
				ready = false
				handedOut++
				p := capturePacket{data: pcm16(packet, 1), frames: packet, devPos: pos, flags: bufferFlagsDataDiscontinuity}
				pos += tt.advance
				return p, sOK
			}
			c.releaseFn = func(frames uint32) {
				if frames == packet {
					released++
				}
			}
			buf := make([]byte, 2*packet)
			if tt.first {
				if n, _, err := c.Read(buf); n != packet || err != nil {
					t.Fatalf("first Read = (%d, %v), want (%d, nil)", n, err, packet)
				}
			}
			n, disc, err := c.Read(buf)
			if !errors.Is(err, tt.want) || (n == packet) != (tt.want == nil) || disc != tt.disc {
				t.Errorf("Read = (%d, %v, %v), want error %v and discontinuity %v", n, disc, err, tt.want, tt.disc)
			}
			if f.waits != tt.waits {
				t.Errorf("Read ended after %d waits, want %d", f.waits, tt.waits)
			}
			if tt.advance > 0 { // the loss is counted once
				if n, disc, err := c.Read(buf); n != packet || disc || err != nil {
					t.Errorf("next Read = (%d, %v, %v), want (%d, false, nil)", n, disc, err, packet)
				}
			}
			if released != handedOut {
				t.Errorf("released %d of %d packets", released, handedOut)
			}
		})
	}
}

// TestReadStallBoundIsPerRead pins that the no-frames bound starts again with each
// Read and counts neither the time between two Reads nor a system suspend: every
// Read here but the first waits 4 s for its packet, one of them across an hour of
// sleep, and the caller is away for a minute after each.
func TestReadStallBoundIsPerRead(t *testing.T) {
	c := silentClient(hrBufferEmpty, deviceStateActive, nil)
	c.releaseFn = func(uint32) {}
	var pos uint64
	calls := 0
	c.getPacketFn = func() (capturePacket, hresult) {
		calls++
		if calls%5 != 1 {
			return capturePacket{}, hrBufferEmpty
		}
		pos += 4
		return capturePacket{data: pcm16(4, 1), frames: 4, devPos: pos}, sOK
	}
	f := useFakeWaits(t, func(i int) (uint32, time.Duration) {
		if i == 5 {
			return waitTimeout, time.Hour
		}
		return timeoutAfterStep(i)
	})
	for i := range 4 {
		if n, disc, err := c.Read(make([]byte, 8)); n != 4 || disc || err != nil {
			t.Fatalf("Read %d = (%d, %v, %v), want (4, false, nil)", i, n, disc, err)
		}
		f.now = f.now.Add(time.Minute)
	}
}

// TestCloseWakesParkedRead parks a Read in the real wait and closes the client. The
// wait has no timeout here, so only the close event can end it.
func TestCloseWakesParkedRead(t *testing.T) {
	c := silentClient(hrBufferEmpty, deviceStateActive, nil)
	var err error
	if c.events[eventAudio], err = windows.CreateEvent(nil, 0, 0, nil); err != nil {
		t.Fatal(err)
	}
	if c.events[eventClose], err = windows.CreateEvent(nil, 1, 0, nil); err != nil {
		t.Fatal(err)
	}
	prev := waitEvents
	t.Cleanup(func() { waitEvents = prev })
	parked, woken := make(chan struct{}), uint32(0)
	waitEvents = func(h []windows.Handle, all bool, _ uint32) (uint32, error) {
		close(parked)
		w, err := prev(h, all, windows.INFINITE)
		woken = w
		return w, err
	}
	done := make(chan error, 1)
	go func() { _, _, err := c.Read(make([]byte, 8)); done <- err }()
	<-parked
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := <-done; !errors.Is(err, ErrClosed) {
		t.Errorf("Read = %v, want ErrClosed", err)
	}
	if woken != eventClose {
		t.Errorf("the wait returned %d, want %d (the close event)", woken, eventClose)
	}
}
