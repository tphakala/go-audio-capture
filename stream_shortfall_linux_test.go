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

const (
	shortfallRate   = 48000
	shortfallPeriod = 960 // 20 ms at 48 kHz, the default; the fakes grant 100 of these when a test leaves the geometry open
	nsPerSec        = int64(time.Second)
)

// fakeClock replaces the clockNow seam so a test advances time by exactly the
// amount each simulated read takes, with no sleeps. Start is far from zero so a
// window that started at "time 0" by mistake would show.
type fakeClock struct {
	now, slept int64 // CLOCK_MONOTONIC (and CLOCK_MONOTONIC_RAW), and what CLOCK_BOOTTIME is ahead of it
	pauseIn    int   // the process is paused right after this many more reads of the clock; 0 is never
	pauseFor   int64
}

func withFakeClock(t *testing.T) *fakeClock {
	t.Helper()
	c := &fakeClock{now: 1_000_000 * nsPerSec, slept: 3600 * nsPerSec} // a host that has been suspended before
	prev := clockNow
	clockNow = func(id int32) int64 {
		now := c.now
		if id == unix.CLOCK_BOOTTIME {
			now += c.slept
		}
		if c.pauseIn > 0 {
			c.pauseIn--
			if c.pauseIn == 0 {
				c.now += c.pauseFor
			}
		}
		return now
	}
	t.Cleanup(func() { clockNow = prev })
	return c
}

// newShortfallStream opens a 1 ch S16 stream at 48 kHz with the given geometry
// (0 for the default) on p and returns it with a period-sized read buffer.
func newShortfallStream(t *testing.T, p pcm, periodFrames, periods int) (s *Stream, buf []byte) {
	t.Helper()
	withOpenPCM(t, func(_, _ int) (pcm, error) { return p, nil })
	s, err := Open(Config{Device: hwAddrCard1, Rate: shortfallRate, Channels: 1, Format: FormatS16LE, PeriodFrames: periodFrames, Periods: periods})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, make([]byte, shortfallPeriod*s.frameBytes)
}

// paced returns a readFn that delivers one period per call and advances the
// clock by the time the device needs to produce it at ratio x real time, so
// ratio 1.0 is a healthy device and 0.65 the device from issue 27. Time is
// advanced in exact int64 nanoseconds from a running call count (one period is
// exactly 20 ms), so a healthy stream accumulates no rounding error over
// simulated hours.
func paced(c *fakeClock, ratioNum, ratioDen int64) func() (int, error) {
	const periodNs = int64(shortfallPeriod) * nsPerSec / shortfallRate
	var calls int64
	base := c.now
	return func() (int, error) {
		calls++
		c.now = base + calls*periodNs*ratioDen/ratioNum
		return shortfallPeriod, nil
	}
}

// readFor reads until the fake clock has advanced d, failing on any error, and
// returns the error the first failing Read gave (nil when none).
func readFor(c *fakeClock, s *Stream, buf []byte, d time.Duration) error {
	end := c.now + int64(d)
	for c.now < end {
		if _, err := s.Read(buf); err != nil {
			return err
		}
	}
	return nil
}

func TestShortfallHealthyStreamAtRealTimeNeverFlags(t *testing.T) {
	c := withFakeClock(t)
	fp := &fakePCM{}
	fp.readFn = paced(c, 1, 1)
	s, buf := newShortfallStream(t, fp, 0, 0)
	// 200 s is 100 windows of 2 s, exactly at real time.
	if err := readFor(c, s, buf, 200*time.Second); err != nil {
		t.Fatalf("Read at exactly real time: %v", err)
	}
	if fp.statuses != 1 {
		t.Errorf("STATUS issued %d times, want only the one of the first Read", fp.statuses)
	}
}

func TestShortfallSlowDeviceFlagsWithTypedError(t *testing.T) {
	c := withFakeClock(t)
	fp := &fakePCM{}
	fp.readFn = paced(c, 65, 100)
	s, buf := newShortfallStream(t, fp, 0, 0)

	start := c.now
	err := readFor(c, s, buf, 60*time.Second)
	if err == nil {
		t.Fatal("a device at 0.65 x real time was never flagged")
	}
	se, ok := errors.AsType[*ShortfallError](err)
	if !ok {
		t.Fatalf("err = %v, want *ShortfallError", err)
	}
	if !errors.Is(err, ErrDeviceStalled) {
		t.Errorf("errors.Is(err, ErrDeviceStalled) = false for %v", err)
	}
	if se.Rate != shortfallRate || se.Window < 2*time.Second || se.Window > 2070*time.Millisecond { // a read takes 31 ms
		t.Errorf("Rate, Window = %d, %v, want %d, 2s and at most two reads more", se.Rate, se.Window, shortfallRate)
	}
	if se.PeriodFrames != 960 || se.Periods != 100 || se.BufferFrames != 96000 {
		t.Errorf("geometry = %d x %d, buffer %d, want the negotiated 960 x 100, 96000", se.PeriodFrames, se.Periods, se.BufferFrames)
	}
	if se.Expected <= se.Delivered || se.Delivered <= 0 {
		t.Errorf("Expected %d, Delivered %d: want 0 < Delivered < Expected", se.Expected, se.Delivered)
	}
	// The first window starts after the first read and is 2 s long, so the flag
	// comes at the first evaluation after it, not later.
	if took := time.Duration(c.now - start); took > 4*time.Second {
		t.Errorf("flagged after %v of capture, want within the first window or two", took)
	}
}

func TestShortfallFlagWithGoneDeviceIsErrDeviceGone(t *testing.T) {
	c := withFakeClock(t)
	fp := &fakePCM{probeFn: func() error { return unix.ENODEV }}
	fp.readFn = paced(c, 65, 100)
	s, buf := newShortfallStream(t, fp, 0, 0)
	if err := readFor(c, s, buf, 60*time.Second); !errors.Is(err, ErrDeviceGone) {
		t.Errorf("err = %v, want ErrDeviceGone when the probe shows the device gone", err)
	}
}

func TestShortfallCloseWinsOverFlag(t *testing.T) {
	c := withFakeClock(t)
	fp := &fakePCM{}
	var s *Stream
	paceFn := paced(c, 65, 100)
	fp.readFn = func() (int, error) {
		entered := c.now
		n, err := paceFn()
		// Close lands while the read that ends the window is in flight.
		if s.run.at != 0 && entered-s.run.at >= s.window {
			_ = s.Close()
		}
		return n, err
	}
	var buf []byte
	s, buf = newShortfallStream(t, fp, 0, 0)
	if err := readFor(c, s, buf, 60*time.Second); !errors.Is(err, ErrClosed) {
		t.Errorf("err = %v, want ErrClosed: a Close wins over a shortfall", err)
	}
}

// shortOffset makes ringPCM the device of issue 27: 0.65 of the nominal rate.
const shortOffset = -35 * shortfallRate / 100

// newShortfallRing starts a stream on a ringPCM with the given geometry and rate
// offset and returns it with a buffer of one period.
func newShortfallRing(t *testing.T, periodFrames, periods int, rateOffset int64) (*Stream, *ringPCM, []byte) {
	t.Helper()
	r := &ringPCM{c: withFakeClock(t), rateOffset: rateOffset}
	s, _ := newShortfallStream(t, r, periodFrames, periods)
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	return s, r, make([]byte, s.cfg.PeriodFrames*s.frameBytes)
}

// untilFull is how long the device needs to fill the rest of the ring.
func (r *ringPCM) untilFull() int64 { return nsIn(r.ring()-r.avail(), int(r.rate())) }

// overrun keeps the consumer away until past nanoseconds after the ring is full.
func (r *ringPCM) overrun(past int64) { r.c.now += r.untilFull() + past }

// TestShortfallIsFoundAcrossOverruns pins that overruns do not hide a short device
// from a consumer that empties the ring after each: the time to the error is the
// window plus what the stream did not run.
func TestShortfallIsFoundAcrossOverruns(t *testing.T) {
	const sec = nsPerSec
	for _, tt := range []struct {
		name     string
		periods  int   // of 20 ms
		overruns int   // how often the consumer goes away; -1 is forever
		every    int64 // how long after the start or the last overrun
		within   int64
	}{
		{"2 s buffer, no overrun", 100, 0, 0, 2100 * ms},
		{"2 s buffer, one overrun", 100, 1, sec, 4300 * ms},
		{"2 s buffer, two reads between overruns", 100, -1, 1, 3500 * ms},
		{"80 ms buffer, every 0.5 s", 4, -1, 500 * ms, 3000 * ms},
		{"80 ms buffer, two reads between overruns", 4, -1, 1, 4200 * ms},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, r, buf := newShortfallRing(t, shortfallPeriod, tt.periods, shortOffset)
			begin, left := r.c.now, tt.overruns
			next := begin + tt.every
			for reads := 0; ; reads++ {
				if left != 0 && r.c.now >= next && reads >= 2 {
					reads = 0
					left--
					r.overrun(100 * ms)
					next = r.c.now + tt.every
				}
				_, err := s.Read(buf)
				took := r.c.now - begin
				if err != nil {
					if _, ok := errors.AsType[*ShortfallError](err); !ok {
						t.Fatalf("err = %v, want *ShortfallError", err)
					}
					return
				}
				if took > tt.within {
					t.Fatalf("not flagged after %v and %d overruns", time.Duration(took), s.Xruns())
				}
			}
		})
	}
}

// TestShortfallHealthyDeviceNeverFlagsAcrossRecoveries is the other side: a device
// that starts capturing 10 ms after each restart, a consumer that lets it stop after
// every few reads, and a gap after each stop. None of that is the device being short.
func TestShortfallHealthyDeviceNeverFlagsAcrossRecoveries(t *testing.T) {
	// Stopped for a buffer's time: with much more, the 20 ms case never fills a window.
	overrun := func(r *ringPCM) { r.overrun(nsIn(r.ring(), shortfallRate)) }
	// Just before a period is complete: the driver has not reported its frames yet.
	suspend := func(r *ringPCM) {
		r.c.now += nsIn(int64(r.gotPeriodFrames), shortfallRate) * 98 / 100
		r.suspend()
		r.c.slept += 60 * nsPerSec
	}
	for _, geo := range []struct {
		name            string
		frames, periods int
	}{{"20 ms", 240, 4}, {"80 ms", 960, 4}, {"1 s, 2 periods", 24000, 2}, {"2 s", 960, 100}} {
		for _, stop := range []struct {
			name    string
			event   func(r *ringPCM)
			resumes bool
		}{{"overrun", overrun, false}, {"suspend", suspend, false}, {"suspend, resumed in place", suspend, true}} {
			t.Run(geo.name+"/"+stop.name, func(t *testing.T) {
				s, r, buf := newShortfallRing(t, geo.frames, geo.periods, 0)
				r.resumes, r.stepped, r.startLag = stop.resumes, true, 10*ms
				for begin := r.c.now; r.c.now-begin < 20*s.window; {
					for range 4 {
						if _, err := s.Read(buf); err != nil {
							t.Fatalf("Read after %d recoveries: %v", s.Xruns(), err)
						}
					}
					stop.event(r)
				}
			})
		}
	}
}

// TestShortfallCountsRunTimeOnly pins what the error reports when the window spans
// a stop: the time the device ran, without the 10 s the consumer or the system was
// away, and the frames it captured in that time, the ones unread at the stop included.
func TestShortfallCountsRunTimeOnly(t *testing.T) {
	const away = 10 * nsPerSec
	suspend := func(r *ringPCM) {
		r.c.now += 50 * ms
		r.suspend()
		r.c.now += away
		r.c.slept += away
	}
	for _, tt := range []struct {
		name    string
		stop    func(r *ringPCM)
		resumes bool
	}{
		{"overrun", func(r *ringPCM) { r.overrun(away) }, false},
		{"suspend", suspend, false},
		{"suspend, resumed in place", suspend, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, r, buf := newShortfallRing(t, shortfallPeriod, 4, shortOffset)
			r.resumes = tt.resumes
			if err := readFor(r.c, s, buf, 1500*time.Millisecond); err != nil {
				t.Fatalf("flagged inside the first window: %v", err)
			}
			tt.stop(r)
			err := readFor(r.c, s, buf, 5*time.Second)
			se, ok := errors.AsType[*ShortfallError](err)
			if !ok {
				t.Fatalf("err = %v, want *ShortfallError", err)
			}
			if s.Xruns() != 1 {
				t.Errorf("Xruns = %d, want 1", s.Xruns())
			}
			if se.Window < 2*time.Second || se.Window > 2070*time.Millisecond { // a read takes 31 ms
				t.Errorf("Window = %v, want 2s of run time and at most two reads more", se.Window)
			}
			captured := framesIn(int64(se.Window), int(r.rate()))
			var twice int64 // frames counted on both sides of the stop
			if tt.resumes {
				twice = framesIn(50*ms, int(r.rate()))
			}
			if diff := se.Delivered - captured; diff < -5 || diff > twice+5 {
				t.Errorf("Delivered = %d, the device captured %d", se.Delivered, captured)
			}
		})
	}
}

// TestShortfallUnknownStopDropsOnlyItsRun covers the stops whose time is unknown:
// the run they end is dropped, because how long the device ran is not known, and
// the runs before it stay.
func TestShortfallUnknownStopDropsOnlyItsRun(t *testing.T) {
	for _, tt := range []struct {
		name string
		stop func(r *ringPCM)
	}{
		{"stamp latched at START", func(r *ringPCM) {
			r.stamp = func(int64) int64 { return r.started }
			r.overrun(100 * ms)
		}},
		{"STATUS fails", func(r *ringPCM) { r.statusErr = unix.EIO; r.overrun(100 * ms) }},
		{"suspend after an overrun", func(r *ringPCM) { r.overrun(100 * ms); r.suspend() }},
		{"stall", func(r *ringPCM) { r.stalled = r.c.now }},
	} {
		t.Run(tt.name+"/short device", func(t *testing.T) {
			s, r, buf := newShortfallRing(t, shortfallPeriod, 4, shortOffset)
			run := func(d time.Duration) {
				t.Helper()
				if err := readFor(r.c, s, buf, d); err != nil {
					t.Fatalf("flagged too early: %v", err)
				}
			}
			run(1500 * time.Millisecond)
			r.overrun(100 * ms)
			run(400 * time.Millisecond)
			tt.stop(r)
			mustRead(t, s, buf)
			mustRead(t, s, buf)
			r.stamp, r.statusErr = nil, nil
			if s.Xruns() != 2 {
				t.Fatalf("Xruns = %d, want 2", s.Xruns())
			}
			// 1.6 s are on record; starting over would take 2 s more.
			err := readFor(r.c, s, buf, time.Second)
			if _, ok := errors.AsType[*ShortfallError](err); !ok {
				t.Errorf("err = %v within 1 s of the unknown stop, want *ShortfallError", err)
			}
		})
		t.Run(tt.name+"/healthy device, consumer behind", func(t *testing.T) {
			s, r, buf := newShortfallRing(t, shortfallPeriod, 4, 0)
			for range 200 {
				for range 3 {
					if _, err := s.Read(buf); err != nil {
						t.Fatalf("Read after %d recoveries: %v", s.Xruns(), err)
					}
					r.stamp, r.statusErr = nil, nil
				}
				r.c.now += 64 * ms // 0.8 of the buffer, unread at the next Read
				mustRead(t, s, buf)
				tt.stop(r)
			}
		})
	}
}

func TestShortfallPauseLongerThanBufferDoesNotFlag(t *testing.T) {
	c := withFakeClock(t)
	var recovered []error
	fp := &fakePCM{recoverFn: okRecover(&recovered)}
	healthy := paced(c, 1, 1)
	pauses := 0
	next := c.now + 500*int64(time.Millisecond)
	fp.readFn = func() (int, error) {
		// Every 0.5 s the consumer stalls for 300 ms (buffer is 80 ms): the kernel
		// overruns and Read recovers; the stalled time is not a device shortfall.
		if c.now >= next && pauses < 100 {
			pauses++
			c.now += 300 * int64(time.Millisecond)
			next = c.now + 500*int64(time.Millisecond)
			healthy = paced(c, 1, 1)
			return 0, unix.EPIPE
		}
		return healthy()
	}
	s, buf := newShortfallStream(t, fp, shortfallPeriod, 4)
	if err := readFor(c, s, buf, 60*time.Second); err != nil {
		t.Fatalf("Read with periodic consumer stalls flagged: %v", err)
	}
	if len(recovered) == 0 {
		t.Fatal("test did not exercise a recovery")
	}
}

func TestShortfallHalfPercentSlowDeviceOverAnHourDoesNotFlag(t *testing.T) {
	c := withFakeClock(t)
	fp := &fakePCM{}
	fp.readFn = paced(c, 995, 1000)
	s, buf := newShortfallStream(t, fp, 0, 0)
	if err := readFor(c, s, buf, time.Hour); err != nil {
		t.Fatalf("a 0.5%% slow device flagged: %v", err)
	}
}

// TestShortfallTellsTheReaderFromTheDevice lets the consumer of a 2 s buffer fall
// behind again and again, for random times, and pauses the process at a random clock
// read or inside STATUS. The frames that wait in the ring must neither hide a device
// that is 20 to 60% short nor flag a healthy one, whose consumer also overruns, is
// paused inside ReadI, and may not learn when the stream stopped.
func TestShortfallTellsTheReaderFromTheDevice(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range 600 {
		short := i%2 == 0
		var offset int64
		if short {
			offset = -shortfallRate * (20 + rng.Int64N(41)) / 100
		}
		s, r, buf := newShortfallRing(t, shortfallPeriod, 100, offset)
		r.startLag = 10 * ms
		if i%4 == 1 {
			r.stamp = func(int64) int64 { return r.started }
		}
		var err error
		for begin := r.c.now; err == nil && r.c.now-begin < 30*nsPerSec; {
			if rng.IntN(1+i%7*10) == 0 {
				away := rng.Int64N(2500 * ms)
				if short { // no overrun, which Read reports in its own way
					away = min(away, max(r.untilFull()-100*ms, 0))
				}
				r.c.now += away
			}
			if room := r.untilFull() - 100*ms; room > 0 && rng.IntN(20) == 0 {
				if rng.IntN(2) == 0 {
					r.c.pauseIn, r.c.pauseFor = 1+rng.IntN(6), rng.Int64N(room)
				} else {
					r.statusIn, r.statusLate = 1, rng.Int64N(room)
				}
			}
			if !short && rng.IntN(20) == 0 {
				r.lateBy = rng.Int64N(4 * nsPerSec)
			}
			_, err = s.Read(buf)
		}
		_, flagged := errors.AsType[*ShortfallError](err)
		if err != nil && !flagged || flagged != short {
			t.Fatalf("stream %d, %d frames/s off its rate: err = %v after %d xruns", i, offset, err, s.Xruns())
		}
	}
}

// TestShortfallRunStartsAtTheRecovery has a consumer that is away again right after
// each recovery and overruns soon after: the audio that waits when it goes on reading
// was captured before that Read, so it must not count for the time after it.
func TestShortfallRunStartsAtTheRecovery(t *testing.T) {
	s, r, buf := newShortfallRing(t, shortfallPeriod, 100, shortOffset)
	var err error
	for begin := r.c.now; err == nil && r.c.now-begin < 60*nsPerSec; r.overrun(100 * ms) {
		if _, err = s.Read(buf); err == nil {
			r.c.now += 1500 * ms
			_, err = s.Read(buf)
		}
	}
	if _, ok := errors.AsType[*ShortfallError](err); !ok {
		t.Errorf("err = %v after %d overruns, want *ShortfallError", err, s.Xruns())
	}
}

// TestShortfallPauseAtStatus pauses the process between the clock and the STATUS of a
// window whose reader is half a second behind. The unread count then belongs to a later
// time than the clock, and the next window must not take it for the earlier one.
func TestShortfallPauseAtStatus(t *testing.T) {
	for _, late := range []bool{false, true} {
		s, r, buf := newShortfallRing(t, shortfallPeriod, 100, 0)
		if err := readFor(r.c, s, buf, 1700*time.Millisecond); err != nil {
			t.Fatal(err)
		}
		r.c.now += 500 * ms
		if late {
			r.statusIn, r.statusLate = 1, 600*ms
		} else {
			r.c.pauseIn, r.c.pauseFor = 3, 600*ms // entered, returned, and the clock before STATUS
		}
		if err := readFor(r.c, s, buf, 10*time.Second); err != nil {
			t.Errorf("pause after STATUS %v: Read = %v on a healthy device", late, err)
		}
	}
}

func TestShortfallNeedsTheUnreadCount(t *testing.T) {
	// Without the unread count a short device looks like a consumer that is behind, so
	// a window whose STATUS fails is not judged, and the next one is.
	s, r, buf := newShortfallRing(t, shortfallPeriod, 100, shortOffset)
	mustRead(t, s, buf)
	r.statusErr = unix.EIO
	if err := readFor(r.c, s, buf, 10*time.Second); err != nil {
		t.Fatalf("Read while STATUS fails: %v", err)
	}
	r.statusErr = nil
	err := readFor(r.c, s, buf, 4200*time.Millisecond)
	if _, ok := errors.AsType[*ShortfallError](err); !ok {
		t.Errorf("err = %v once STATUS answers again, want *ShortfallError", err)
	}
}

// lateStatus is a process that is paused in every STATUS, for longer than a period.
type lateStatus struct{ *ringPCM }

func (l lateStatus) Status() (alsa.Status, error) {
	st, err := l.ringPCM.Status()
	l.c.now += 30 * ms
	return st, err
}

func TestShortfallGivesUpOnALateStatus(t *testing.T) {
	// An unread count that never belongs to a known time cannot tell a short device from
	// a slow reader either, and Read must not go on asking.
	r := &ringPCM{c: withFakeClock(t), rateOffset: shortOffset}
	s, buf := newShortfallStream(t, lateStatus{r}, shortfallPeriod, 100)
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	if err := readFor(r.c, s, buf, 10*time.Second); err != nil {
		t.Errorf("Read = %v", err)
	}
	if most := 3 * (1 + 5); r.statuses > most {
		t.Errorf("STATUS asked %d times in 10 s, want at most 3 at the first Read and per window", r.statuses)
	}
}

func TestShortfallWindowCoversLongPeriods(t *testing.T) {
	// One period may be missing from the count, so a 200 ms period needs 4 s for that
	// to stay at half the tolerance. The device grants it although 20 ms were asked for.
	s, _ := newShortfallStream(t, &fakePCM{grants: 9600}, shortfallPeriod, 10)
	if want := 4 * nsPerSec; s.window != want {
		t.Errorf("window = %v, want %v", time.Duration(s.window), time.Duration(want))
	}
}

func TestShortfallWithoutStartDoesNotFlag(t *testing.T) {
	// Read before Start, and a clock far from zero: the window starts at the first
	// successful read, not at Open, so the huge clock value cannot read as a long
	// window of nothing delivered.
	c := withFakeClock(t)
	fp := &fakePCM{}
	fp.readFn = paced(c, 1, 1)
	s, buf := newShortfallStream(t, fp, 0, 0)
	if _, err := s.Read(buf); err != nil {
		t.Fatalf("first Read: %v", err)
	}
	if err := readFor(c, s, buf, 10*time.Second); err != nil {
		t.Fatalf("Read without Start flagged: %v", err)
	}
}

func TestShortfallClockFarFromZeroKeepsInt64(t *testing.T) {
	// 768 kHz over a 2 s window: expected frames is elapsed_ns x rate, about
	// 1.5e15 before the division by 1e9, which only int64 arithmetic holds.
	c := withFakeClock(t)
	fp := &fakePCM{}
	withOpenPCM(t, func(_, _ int) (pcm, error) { return fp, nil })
	s, err := Open(Config{Device: hwAddrCard1, Rate: 768000, Channels: 1, Format: FormatS16LE})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	period := int64(s.Negotiated().PeriodFrames)
	var frames int64
	base := c.now
	fp.readFn = func() (int, error) {
		frames += period
		c.now = base + frames*nsPerSec/768000
		return int(period), nil
	}
	buf := make([]byte, int(period)*s.frameBytes)
	if err := readFor(c, s, buf, 30*time.Second); err != nil {
		t.Fatalf("768 kHz stream at real time flagged: %v", err)
	}
}

func TestShortfallWindowRestartsAfterEachEvaluation(t *testing.T) {
	// 20 s of healthy capture (10 windows), then a device that drops to 0.65 x
	// real time. A window that kept accumulating across evaluations would dilute
	// the slow phase with the healthy 20 s and need about 8 s to flag; a window
	// that restarts flags at its first evaluation after the change.
	c := withFakeClock(t)
	fp := &fakePCM{}
	healthy := paced(c, 1, 1)
	var slow func() (int, error)
	fp.readFn = func() (int, error) {
		if slow != nil {
			return slow()
		}
		return healthy()
	}
	s, buf := newShortfallStream(t, fp, 0, 0)
	if err := readFor(c, s, buf, 20*time.Second); err != nil {
		t.Fatalf("healthy phase flagged: %v", err)
	}
	slow = paced(c, 65, 100)
	changed := c.now
	err := readFor(c, s, buf, 60*time.Second)
	if _, ok := errors.AsType[*ShortfallError](err); !ok {
		t.Fatalf("err = %v, want *ShortfallError after the device slowed down", err)
	}
	if took := time.Duration(c.now - changed); took > 5*time.Second {
		t.Errorf("flagged %v after the slowdown, want within about two windows", took)
	}
}

// TestShortfallJudgesEachRunOnce is the same for the runs that overruns ended, and
// for the slack their stops add: neither may carry over into the next window.
func TestShortfallJudgesEachRunOnce(t *testing.T) {
	s, r, buf := newShortfallRing(t, shortfallPeriod, 4, 0)
	phase := func(d int64) error { // ends with an overrun
		for end := r.c.now + d; r.c.now < end; {
			if err := readFor(r.c, s, buf, 500*time.Millisecond); err != nil {
				return err
			}
			r.overrun(ms)
		}
		return nil
	}
	if err := phase(20 * nsPerSec); err != nil {
		t.Fatalf("healthy phase flagged: %v", err)
	}
	mustRead(t, s, buf)
	r.rateOffset = shortOffset // right after a restart: the model derives its past from the rate
	changed := r.c.now
	err := phase(60 * nsPerSec)
	if _, ok := errors.AsType[*ShortfallError](err); !ok {
		t.Fatalf("err = %v, want *ShortfallError after the device slowed down", err)
	}
	if took := time.Duration(r.c.now - changed); took > 6*time.Second {
		t.Errorf("flagged %v after the slowdown, want within about two windows of run time", took)
	}
}

func TestShortfallThresholdIsTolerancePlusAPeriod(t *testing.T) {
	// A 20 ms period is 1% of the 2 s window and the tolerance is 10%, so a device
	// flags only when it is more than about 11% short.
	for _, tc := range []struct {
		name     string
		num, den int64
		wantFlag bool
	}{
		{"10.5% short is inside", 895, 1000, false},
		{"12.5% short is outside", 875, 1000, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := withFakeClock(t)
			fp := &fakePCM{}
			fp.readFn = paced(c, tc.num, tc.den)
			s, buf := newShortfallStream(t, fp, 0, 0)
			err := readFor(c, s, buf, 60*time.Second)
			if _, flagged := errors.AsType[*ShortfallError](err); flagged != tc.wantFlag {
				t.Errorf("flagged = %v (err %v), want %v", flagged, err, tc.wantFlag)
			}
		})
	}
}

func TestShortfallReadSizesMayDiffer(t *testing.T) {
	// The frames of a window must be the ones its time covers: a read that blocks
	// for longer than a window, followed by one of a single period, is real time.
	c := withFakeClock(t)
	fp := &fakePCM{}
	calls := 0
	fp.readFn = func() (int, error) {
		n := int64(shortfallPeriod)
		if calls%2 == 0 {
			n = 3 * shortfallRate
		}
		calls++
		c.now += n * nsPerSec / shortfallRate
		return int(n), nil
	}
	s, _ := newShortfallStream(t, fp, 0, 0)
	buf := make([]byte, 3*shortfallRate*s.frameBytes)
	if err := readFor(c, s, buf, time.Minute); err != nil {
		t.Fatalf("reads of different sizes at real time flagged: %v", err)
	}
}

func TestShortfallLongGapDoesNotOverflowExpected(t *testing.T) {
	// A read that returns days after the window started: elapsed_ns x rate would
	// wrap int64 (at 48 kHz after about 53 hours) and make the expected count
	// negative, so the shortfall would pass unnoticed.
	c := withFakeClock(t)
	fp := &fakePCM{}
	fp.readFn = func() (int, error) { return shortfallPeriod, nil }
	s, buf := newShortfallStream(t, fp, 0, 0)
	if _, err := s.Read(buf); err != nil {
		t.Fatalf("first Read: %v", err)
	}
	const gap = 4 * 24 * time.Hour
	c.now += int64(gap)
	_, err := s.Read(buf)
	se, ok := errors.AsType[*ShortfallError](err)
	if !ok {
		t.Fatalf("Read after a %s gap = %v, want *ShortfallError", gap, err)
	}
	if want := int64(gap/time.Second) * shortfallRate; se.Expected != want {
		t.Errorf("Expected = %d, want %d", se.Expected, want)
	}
}
