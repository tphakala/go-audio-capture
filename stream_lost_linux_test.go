//go:build linux

package capture

import (
	"errors"
	"math/rand/v2"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tphakala/go-audio-capture/internal/alsa"
)

const ms = int64(time.Millisecond)

// ringPCM models a capture stream on the fake clock: the device fills the ring at
// exactly the nominal rate from START, an unread buffer's worth stops it, and the
// pointers freeze at the stop. That is the part of the kernel LostFrames relies
// on, so a test can compare the count with what the model really lost.
type ringPCM struct {
	fakePCM
	c       *fakeClock
	started int64 // START, where both pointers were zero
	read    int64 // frames returned since then
	stopped int64 // when the stream stopped; 0 while it runs
	stopErr error // what ReadI returns once stopped: EPIPE or ESTRPIPE

	lateBy     int64                  // the next successful ReadI returns this much later than its copy
	stallFor   int64                  // the next ReadI times out (EIO) after this long
	restartFor int64                  // the next Recover returns this long after START
	resumes    bool                   // Recover resumes a suspend in place: the ring survives
	stamp      func(stop int64) int64 // what trigger_tstamp reports for a stop; nil is the stop itself
	statusErr  error
}

func (r *ringPCM) avail() int64 {
	end := r.c.now
	if r.stopped != 0 {
		end = r.stopped
	}
	return framesIn(end-r.started, shortfallRate) - r.read
}

// update stops the stream at the moment the ring filled, as a period interrupt
// would have.
func (r *ringPCM) update() {
	if r.stopped == 0 && r.avail() >= 4*shortfallPeriod {
		r.stopped = r.started + (r.read+4*shortfallPeriod)*nsPerSec/shortfallRate
		r.stopErr = unix.EPIPE
	}
}

func (r *ringPCM) Start() error {
	r.started, r.read, r.stopped = r.c.now, 0, 0
	return nil
}

func (r *ringPCM) ReadI(_ []byte, frames int) (int, error) {
	r.c.now += 1000 // a system call takes time, so no two events share a stamp
	r.update()
	if r.stopped != 0 {
		return 0, r.stopErr
	}
	if r.stallFor != 0 {
		r.c.now += r.stallFor
		r.stallFor = 0
		return 0, unix.EIO
	}
	if short := int64(frames) - r.avail(); short > 0 {
		r.c.now += (short*nsPerSec + shortfallRate - 1) / shortfallRate
	}
	r.read += int64(frames)
	r.c.now += r.lateBy
	r.lateBy = 0
	return frames, nil
}

func (r *ringPCM) Recover(err error) error {
	r.c.now += ms // the restart takes time too
	if r.resumes && errors.Is(r.stopErr, unix.ESTRPIPE) {
		// The device did not capture while stopped; move its origin past the gap.
		r.started += r.c.now - r.stopped
		r.stopped = 0
		return nil
	}
	_ = r.Start()
	r.c.now += r.restartFor
	r.restartFor = 0
	return nil
}

func (r *ringPCM) Status() (alsa.Status, error) {
	if r.statusErr != nil {
		return alsa.Status{}, r.statusErr
	}
	r.update()
	st := alsa.Status{Running: r.stopped == 0, Avail: r.avail(), Trigger: r.started}
	if r.stopped != 0 {
		st.Trigger = r.stopped
		if r.stamp != nil {
			st.Trigger = r.stamp(r.stopped)
		}
	}
	return st, nil
}

// newRingStream opens and starts a stream on a fresh ringPCM with the default
// geometry (960 x 4 at 48 kHz) and a fake suspend clock.
func newRingStream(t *testing.T) (s *Stream, r *ringPCM, slept *int64) {
	t.Helper()
	r = &ringPCM{c: withFakeClock(t)}
	slept = new(int64)
	prev := sleepTime
	sleepTime = func() int64 { return *slept }
	t.Cleanup(func() { sleepTime = prev })
	withOpenPCM(t, func(_, _ int) (pcm, error) { return r, nil })
	s, err := Open(Config{Device: hwAddrCard1, Rate: shortfallRate, Channels: 1, Format: FormatS16LE})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	return s, r, slept
}

func mustRead(t *testing.T, s *Stream, buf []byte) int64 {
	t.Helper()
	n, err := s.Read(buf)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	return int64(n)
}

// TestLostFramesKeepsTheTimeline is the contract a consumer builds on: whatever
// happens between reads, delivered + lost + still unread equals the time since
// Start at the nominal rate.
func TestLostFramesKeepsTheTimeline(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	for range 200 {
		s, r, slept := newRingStream(t)
		begin := r.c.now
		var delivered, events int64
		for range 60 {
			if rng.IntN(4) == 0 { // a second overrun before the first one's data arrives
				r.restartFor = 100 * ms
			}
			switch rng.IntN(5) {
			case 0: // the consumer is away, for up to three buffers
				r.c.now += rng.Int64N(240 * ms)
			case 1: // the process is paused inside ReadI after the copy
				r.lateBy = rng.Int64N(240 * ms)
			case 2: // system suspend
				r.update()
				if r.stopped == 0 {
					r.stopped, r.stopErr = r.c.now, unix.ESTRPIPE
				}
				*slept += rng.Int64N(10 * nsPerSec)
				r.resumes = rng.IntN(2) == 0
			}
			before := s.Xruns()
			delivered += mustRead(t, s, make([]byte, 2*(1+rng.IntN(1920))))
			events += int64(s.Xruns() - before)
			r.update()
			now := r.c.now
			if r.stopped != 0 {
				now = r.stopped
			}
			want := framesIn(now-begin+s.slept, shortfallRate)
			got := delivered + int64(s.LostFrames()) + r.avail()
			// Each recovery rounds its times to whole frames.
			if diff := got - want; diff < -3*events-1 || diff > 3*events+1 {
				t.Fatalf("after %d recoveries: delivered %d + lost %d + unread %d = %d, want %d", events, delivered, s.LostFrames(), r.avail(), got, want)
			}
		}
	}
}

// TestLostFramesWithoutAStopTime covers the gaps where the kernel does not say
// when delivery broke. The estimate then counts from the last read, which for a
// reader that keeps up is the same number.
func TestLostFramesWithoutAStopTime(t *testing.T) {
	overrun := func(r *ringPCM, _ func()) { r.c.now += 300 * ms }
	latched := func(r *ringPCM) { r.stamp = func(int64) int64 { return r.started } }
	for _, tt := range []struct {
		name    string
		setup   func(r *ringPCM)
		gap     func(r *ringPCM, read func())
		missing int64 // frames each gap may be short by
	}{
		{"stamp latched at START", latched, overrun, 0},
		{"stamp on another clock", func(r *ringPCM) { r.stamp = func(stop int64) int64 { return stop + 1<<60 } }, overrun, 0},
		{"STATUS fails", func(r *ringPCM) { r.statusErr = unix.EIO }, overrun, 0},
		{"stall", func(*ringPCM) {}, func(r *ringPCM, _ func()) { r.stallFor = 110 * ms }, 0},
		// 40 ms of the ring is unread after the read, so it fills 40 ms later and the
		// 5 ms until the next Read is all the estimate cannot see.
		{"stamp latched, reader behind", latched, func(r *ringPCM, read func()) {
			r.c.now += 60 * ms
			read()
			r.c.now += 45 * ms
		}, 6 * shortfallRate / 1000},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, r, _ := newRingStream(t)
			tt.setup(r)
			buf := make([]byte, shortfallPeriod*s.frameBytes)
			begin := r.c.now
			var delivered int64
			read := func() { delivered += mustRead(t, s, buf) }
			// Two gaps, so the second one meets the state the first recovery left.
			for range 2 {
				for range 5 {
					read()
				}
				tt.gap(r, read)
				read()
			}
			if s.Xruns() != 2 {
				t.Fatalf("Xruns = %d, want 2", s.Xruns())
			}
			want := framesIn(r.c.now-begin, shortfallRate)
			if got := delivered + int64(s.LostFrames()); got < want-2*tt.missing-10 || got > want+10 {
				t.Errorf("delivered %d + lost %d = %d, want %d", delivered, s.LostFrames(), got, want)
			}
		})
	}
}

func TestLostFramesIgnoresFailedAndUnstartedReads(t *testing.T) {
	withFakeClock(t)
	fails := 0
	f := &fakePCM{readFn: func() (int, error) {
		if fails > 0 {
			fails--
			return 0, unix.EPIPE
		}
		return 480, nil
	}}
	s := openLifecycleStream(t, f)
	buf := make([]byte, 480*2)
	// Nothing was being captured before Start, so a recovery there loses nothing.
	// The recovery starts the stream, so the next one is a gap like any other: what
	// the system slept before this stream existed is not part of it.
	prev := sleepTime
	sleepTime = func() int64 { return 3600 * nsPerSec }
	t.Cleanup(func() { sleepTime = prev })
	for range 2 {
		fails = 1
		if _, err := s.Read(buf); err != nil {
			t.Fatalf("Read before Start: %v", err)
		}
	}
	if got := s.LostFrames(); got != 0 {
		t.Errorf("LostFrames = %d after two recoveries before Start, want 0", got)
	}
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	fails = maxRecoveriesWithoutData + 1
	if _, err := s.Read(buf); err == nil {
		t.Fatal("Read = nil error, want a stall")
	}
	if got := s.LostFrames(); got != 0 {
		t.Errorf("LostFrames = %d after a failed Read, want 0", got)
	}
}

// TestPausedProcessIsAnOverrunNotAShortfall pins a partial READI_FRAMES that
// returns only when the paused process runs again (SIGSTOP, the freezer): the
// window then spans the pause, but the stream has already stopped with an overrun,
// which the next Read recovers.
func TestPausedProcessIsAnOverrunNotAShortfall(t *testing.T) {
	s, r, _ := newRingStream(t)
	buf := make([]byte, shortfallPeriod*s.frameBytes)
	begin := r.c.now
	var delivered int64
	for r.c.now-begin < 1900*ms {
		delivered += mustRead(t, s, buf)
	}
	r.lateBy = 1500 * ms
	delivered += mustRead(t, s, buf)
	delivered += mustRead(t, s, buf)
	if s.Xruns() != 1 {
		t.Errorf("Xruns = %d, want 1", s.Xruns())
	}
	want := framesIn(r.c.now-begin, shortfallRate)
	if got := delivered + int64(s.LostFrames()); got < want-10 || got > want+10 {
		t.Errorf("delivered %d + lost %d = %d, want %d", delivered, s.LostFrames(), got, want)
	}
}
