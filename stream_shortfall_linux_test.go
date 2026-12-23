//go:build linux

package capture

import (
	"errors"
	"fmt"
	"math"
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
	if fp.statuses > 201 {
		t.Errorf("STATUS issued %d times in 200 s, want one at the first Read and one per second", fp.statuses)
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
	if se.Rate != shortfallRate || se.Window < 2*time.Second || se.Window > 2100*time.Millisecond { // a read takes 31 ms
		t.Errorf("Rate, Window = %d, %v, want %d, 2s and at most three reads more", se.Rate, se.Window, shortfallRate)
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
	// read reads a short device until an error, with a Close in the read of that number,
	// or in the probe that follows it and finds the device gone.
	read := func(closeIn int, inProbe bool) (reads int, err error) {
		c := withFakeClock(t)
		fp := &fakePCM{}
		s, buf := newShortfallStream(t, fp, 0, 0)
		paceFn := paced(c, 65, 100)
		fp.readFn = func() (int, error) {
			n, err := paceFn()
			reads++
			if reads == closeIn && !inProbe {
				_ = s.Close()
			}
			return n, err
		}
		fp.probeFn = func() error {
			if reads == closeIn {
				_ = s.Close()
			}
			return unix.ENODEV
		}
		return reads, readFor(c, s, buf, 60*time.Second)
	}
	last, err := read(0, false)
	if !errors.Is(err, ErrDeviceGone) {
		t.Fatalf("err = %v, want ErrDeviceGone without a Close", err)
	}
	for _, inProbe := range []bool{false, true} {
		if _, err := read(last, inProbe); !errors.Is(err, ErrClosed) {
			t.Errorf("Close in the probe %v: err = %v, want ErrClosed", inProbe, err)
		}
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
// from a consumer that empties the ring after each, reads only once, or comes late to the
// restart: the time to the error is the window plus what the stream did not run.
func TestShortfallIsFoundAcrossOverruns(t *testing.T) {
	const sec = nsPerSec
	for _, tt := range []struct {
		name     string
		periods  int   // of 20 ms
		overruns int   // how often the consumer goes away; -1 is forever
		every    int64 // how long after the start or the last overrun
		reads    int   // and after how many Reads at least
		late     int64 // how long after Start and each restart the consumer reads; that audio waits when the run opens
		within   int64
	}{
		{"2 s buffer, no overrun", 100, 0, 0, 2, 0, 2100 * ms},
		{"2 s buffer, one overrun", 100, 1, sec, 2, 0, 4300 * ms},
		{"2 s buffer, two reads between overruns", 100, -1, 1, 2, 0, 3500 * ms},
		{"2 s buffer, one read between overruns", 100, -1, 0, 1, 0, 3500 * ms},
		{"2 s buffer, held up after each restart", 100, -1, 0, 1, 1500 * ms, 10 * sec},
		{"80 ms buffer, every 0.5 s", 4, -1, 500 * ms, 2, 0, 3000 * ms},
		{"80 ms buffer, two reads between overruns", 4, -1, 1, 2, 0, 4200 * ms},
		{"80 ms buffer, one read between overruns", 4, -1, 0, 1, 0, 4600 * ms},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, r, buf := newShortfallRing(t, shortfallPeriod, tt.periods, shortOffset)
			begin, left := r.c.now, tt.overruns
			next := begin + tt.every
			r.c.now += tt.late
			for reads := 0; ; reads++ {
				lost := s.LostFrames()
				if left != 0 && r.c.now >= next && reads >= tt.reads {
					reads = 0
					left--
					r.overrun(100 * ms)
					r.restartFor = tt.late
					next = r.c.now + tt.every
				}
				_, err := s.Read(buf)
				took := r.c.now - begin
				if err != nil {
					if _, ok := errors.AsType[*ShortfallError](err); !ok {
						t.Fatalf("err = %v, want *ShortfallError", err)
					}
					if s.LostFrames() != lost {
						t.Errorf("LostFrames went from %d to %d in a Read that failed", lost, s.LostFrames())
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
			if se.Window < 2*time.Second || se.Window > 2100*time.Millisecond { // a read takes 31 ms
				t.Errorf("Window = %v, want 2s of run time and at most three reads more", se.Window)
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
			// 0.6 s of the half window are on record; starting it over would take 1 s more.
			err := readFor(r.c, s, buf, 700*time.Millisecond)
			if _, ok := errors.AsType[*ShortfallError](err); !ok {
				t.Errorf("err = %v within 0.7 s of the unknown stop, want *ShortfallError", err)
			}
		})
		t.Run(tt.name+"/short device, again and again", func(t *testing.T) {
			// The device is short by 15%. A run that does not count must not add a period of
			// slack for its stop either, or that is never found.
			s, r, buf := newShortfallRing(t, 3*shortfallPeriod, 32, -15*shortfallRate/100)
			var err error
			for end := r.c.now + 10*nsPerSec; err == nil && r.c.now < end; {
				if err = readFor(r.c, s, buf, 1300*time.Millisecond); err == nil {
					tt.stop(r)
					_, err = s.Read(buf)
					r.stamp, r.statusErr = nil, nil
				}
			}
			if _, ok := errors.AsType[*ShortfallError](err); !ok {
				t.Errorf("err = %v within 10 s, want *ShortfallError", err)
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
		ring := make([]byte, int(r.ring())*s.frameBytes)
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
			if i%6 < 2 { // Reads of up to the whole ring, which can find all of it waiting
				buf = ring[:s.frameBytes*(1+rng.IntN(int(r.ring())))]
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

// TestShortfallPauseAtStatus pauses the process at each clock read around the STATUS that
// ends a half window, and in STATUS, while the reader is half a second behind. Between the
// clock and STATUS the unread count belongs to a later time than the clock, and the next
// half window must not take it for the earlier one.
func TestShortfallPauseAtStatus(t *testing.T) {
	for pause := range 10 {
		s, r, buf := newShortfallRing(t, shortfallPeriod, 100, 0)
		if err := readFor(r.c, s, buf, 1700*time.Millisecond); err != nil {
			t.Fatal(err)
		}
		r.c.now += 500 * ms
		if pause == 0 {
			r.statusIn, r.statusLate = 1, 600*ms
		} else {
			r.c.pauseIn, r.c.pauseFor = pause, 600*ms
		}
		if err := readFor(r.c, s, buf, 10*time.Second); err != nil {
			t.Errorf("pause at clock read %d (0 is in STATUS): Read = %v on a healthy device", pause, err)
		}
	}
}

// TestShortfallLeavesAStallToTheReadTimeout has a device that goes silent once. The read
// timeout of 2.2 s finds that, up to three Reads later: first come the frames a Read already
// had and the rest of a period, and for a reader that is behind all that waits. One restart
// cures the stall, so it is counted, to within a period, and is no error.
func TestShortfallLeavesAStallToTheReadTimeout(t *testing.T) {
	for _, tt := range []struct{ frames, behind int64 }{{960, 0}, {256, 0}, {441, 0}, {1024, 0}, {24000, 0}, {960, 300 * ms}, {256, 1000 * ms}} {
		t.Run(fmt.Sprintf("Reads of %d frames, %d ms behind", tt.frames, tt.behind/ms), func(t *testing.T) {
			for silent := 5 * nsPerSec; silent < 6100*ms; silent += 65 * ms {
				s, r, _ := newShortfallRing(t, shortfallPeriod, 100, 0)
				buf := make([]byte, tt.frames*int64(s.frameBytes))
				begin, delivered, asked, cured := r.started, int64(0), 0, int64(0)
				for r.c.now-begin < 15*nsPerSec {
					if s.Xruns() == 0 {
						r.c.now = max(r.c.now, begin+nsIn(delivered, shortfallRate)+tt.behind)
						r.stalled = begin + silent
					}
					n, err := s.Read(buf)
					if err != nil {
						t.Fatalf("silent after %d ms: Read = %v, want the stall to be recovered", silent/ms, err)
					}
					delivered += int64(n)
					if cured == 0 && s.Xruns() == 1 {
						asked, cured = r.statuses, r.c.now
					}
				}
				if most := int((r.c.now-cured)/nsPerSec) + 1; r.statuses-asked > most {
					t.Errorf("silent after %d ms: STATUS asked %d times after the restart, want one per second", silent/ms, r.statuses-asked)
				}
				lost := int64(s.LostFrames())
				if s.Xruns() != 1 || lost < framesIn(2200*ms, shortfallRate) {
					t.Errorf("silent after %d ms: %d xruns and %d frames lost, want one of 2.2 s or more", silent/ms, s.Xruns(), lost)
				}
				if diff := delivered + lost + r.avail() - framesIn(r.c.now-begin, shortfallRate); diff > 10 || diff < -shortfallPeriod-10 {
					t.Errorf("silent after %d ms: delivered %d + lost %d is %+d frames off", silent/ms, delivered, lost, diff)
				}
			}
		})
	}
}

func TestShortfallForgetsAShortageWithItsRun(t *testing.T) {
	// The reader is 1 s behind, so it goes on reading while the device pauses for 0.2 s. A
	// half window that ends then waits for the device to go on. STATUS fails meanwhile, which
	// drops the run, and the shortage has to go with it: one STATUS per second again.
	s, r, buf := newShortfallRing(t, shortfallPeriod, 100, 0)
	next := r.c.now + nsPerSec
	read := func() (asked bool) {
		before := r.statuses
		r.c.now = max(r.c.now, next)
		next += 20 * ms
		mustRead(t, s, buf)
		return r.statuses > before
	}
	read()
	for range 3 {
		for !read() {
		}
	}
	r.gapAt, r.gapFor = r.c.now+900*ms, 200*ms
	for !read() {
	}
	if !read() {
		t.Fatal("the half window ended while the device was silent")
	}
	r.statusErr = unix.EIO
	read()
	r.statusErr = nil
	asked := 0
	for range 1000 {
		if read() {
			asked++
		}
	}
	if asked > 21 {
		t.Errorf("STATUS asked in %d Reads of 20 s, want one per second", asked)
	}
}

func TestShortfallLeavesOutTheStartOfTheDevice(t *testing.T) {
	// The device needs 0.5 s before it captures. Nothing tells that time from a silence
	// after the first frames when a signal cuts the first Read short.
	for cut := range 3 { // Reads in a row
		s, r, buf := newShortfallRing(t, shortfallPeriod, 100, 0)
		r.started += 500 * ms
		for range cut {
			r.lateBy = 1
			mustRead(t, s, buf)
		}
		if err := readFor(r.c, s, buf, 5*time.Second); err != nil {
			t.Errorf("%d short Reads: err = %v for a healthy device", cut, err)
		}
	}
}

func TestShortfallAllowsForAStopThatTheCheckFinds(t *testing.T) {
	// The system suspends in the Read that ends a half window, so STATUS finds the stop
	// before a ReadI returns ESTRPIPE. That stop has a period of slack all the same. The
	// device then loses 23% for a second, which is over the limit with one period of slack
	// and under it with two.
	s, r, buf := newShortfallRing(t, shortfallPeriod, 100, 0)
	if err := readFor(r.c, s, buf, 1500*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	for r.c.now+20*ms-s.run.at < s.window/2 {
		mustRead(t, s, buf)
	}
	r.sleepBy = 1
	mustRead(t, s, buf)
	if s.last.at != r.stopped {
		t.Fatal("the half window does not end at the stop")
	}
	mustRead(t, s, buf)
	r.rateOffset = -23 * shortfallRate / 100 // right after a restart: the model derives its past from the rate
	if err := readFor(r.c, s, buf, 1100*time.Millisecond); err != nil {
		t.Errorf("Read = %v within the documented limit", err)
	}
}

func TestShortfallFindsADeviceThatOnlyGivesShortReads(t *testing.T) {
	// A period takes this device longer than the read timeout, so READI_FRAMES returns what
	// came meanwhile, without an error, for good.
	r := &ringPCM{c: withFakeClock(t), rateOffset: -85 * shortfallRate / 100}
	s, _ := newShortfallStream(t, r, 4800, 2)
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	r.c.now += 30 * ms
	err := readFor(r.c, s, make([]byte, 4800*s.frameBytes), 20*time.Second)
	if _, ok := errors.AsType[*ShortfallError](err); !ok || s.Xruns() != 0 {
		t.Errorf("err = %v after %d xruns, want *ShortfallError", err, s.Xruns())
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

// TestShortfallFailedStatusDropsOnlyItsRun is the same for a STATUS that fails at the end
// of a half window: the run before the last overrun stays.
func TestShortfallFailedStatusDropsOnlyItsRun(t *testing.T) {
	s, r, buf := newShortfallRing(t, shortfallPeriod, 4, shortOffset)
	if err := readFor(r.c, s, buf, 1500*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	r.overrun(100 * ms)
	mustRead(t, s, buf)
	r.statusErr = unix.EIO
	for asked := r.statuses; r.statuses == asked; {
		mustRead(t, s, buf)
	}
	r.statusErr = nil
	err := readFor(r.c, s, buf, 700*time.Millisecond)
	if _, ok := errors.AsType[*ShortfallError](err); !ok {
		t.Errorf("err = %v within 0.7 s of the failed STATUS, want *ShortfallError", err)
	}
}

// lateStatus is a process that is paused before the snapshot of the first STATUS calls.
type lateStatus struct {
	*ringPCM
	times int
	by    int64
}

func (l lateStatus) Status() (alsa.Status, error) {
	if l.statuses < l.times {
		l.c.now += l.by
	}
	return l.ringPCM.Status()
}

func TestShortfallGivesUpOnALateStatus(t *testing.T) {
	// An unread count that never belongs to a known time cannot tell a short device from
	// a slow reader, and must not make a healthy one look short. Read does not go on
	// asking either, and the next half window has a new chance.
	for _, tt := range []struct {
		times  int
		by     int64
		offset int64
		short  bool
	}{
		{3, 300 * ms, 0, false},
		{1000, 300 * ms, 0, false},
		{3, 300 * ms, shortOffset, true},
		{1000, 30 * ms, shortOffset, false}, // more than a period is late
	} {
		r := &ringPCM{c: withFakeClock(t), rateOffset: tt.offset}
		s, buf := newShortfallStream(t, lateStatus{r, tt.times, tt.by}, shortfallPeriod, 100)
		if err := s.Start(); err != nil {
			t.Fatal(err)
		}
		err := readFor(r.c, s, buf, 10*time.Second)
		if _, short := errors.AsType[*ShortfallError](err); short != tt.short || err != nil && !short {
			t.Errorf("%d STATUS calls late by %d ms, %d frames/s off: Read = %v", tt.times, tt.by/ms, tt.offset, err)
		}
		if most := 3 * (1 + 10); r.statuses > most {
			t.Errorf("STATUS asked %d times in 10 s, want at most 3 at the first Read and per half window", r.statuses)
		}
	}
}

// TestShortfallFindsAGapInDelivery has a device that captures nothing for a while and goes
// on without an error. Whatever the consumer does, and wherever the gap falls, it must
// not go unnoticed when it is longer than the tolerance and a period, 0.22 s in 2 s.
func TestShortfallFindsAGapInDelivery(t *testing.T) {
	empty := func(r *ringPCM) bool { return r.avail() < shortfallPeriod }
	for _, tt := range []struct {
		name    string
		away    func(r *ringPCM, read, begin int64) int64 // until when the consumer stays away before a Read
		periods int                                       // it reads at once
		from    int64                                     // when the gap comes, in s
		long    int64                                     // the shortest gap that must be reported, in ms
	}{
		{"keeps up", func(r *ringPCM, _, _ int64) int64 { return r.c.now }, 1, 8, 300},
		{"reads in bursts", func(r *ringPCM, _, _ int64) int64 {
			if empty(r) {
				return r.c.now + 200*ms
			}
			return r.c.now
		}, 1, 8, 300},
		{"0.2 s behind", func(_ *ringPCM, read, begin int64) int64 { return begin + 200*ms + read*20*ms }, 1, 8, 300},
		{"1.5 s behind", func(_ *ringPCM, read, begin int64) int64 { return begin + 1500*ms + read*20*ms }, 1, 8, 300},
		{"5% too slow", func(_ *ringPCM, read, begin int64) int64 { return begin + read*21*ms }, 1, 8, 300},
		{"0.09% too slow, 0.4 s behind by then", func(_ *ringPCM, read, begin int64) int64 { return begin + read*20*ms*10009/10000 }, 1, 450, 300},
		{"0.5 s at once, twice a second", func(_ *ringPCM, read, begin int64) int64 { return begin + (read+1)*500*ms }, 25, 8, 300},
		{"1 s at once", func(r *ringPCM, _, _ int64) int64 { return r.c.now }, 50, 8, 400},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for at := int64(0); at < 2000; at += 125 {
				for _, gap := range []int64{150, tt.long} {
					s, r, _ := newShortfallRing(t, shortfallPeriod, 100, 0)
					buf := make([]byte, tt.periods*shortfallPeriod*s.frameBytes)
					begin := r.c.now
					r.gapAt, r.gapFor = begin+tt.from*nsPerSec+at*ms, gap*ms
					var err error
					for read := int64(0); err == nil && r.c.now-begin < (tt.from+8)*nsPerSec; read++ {
						r.c.now = max(r.c.now, tt.away(r, read, begin))
						_, err = s.Read(buf)
					}
					if _, short := errors.AsType[*ShortfallError](err); short != (gap == tt.long) || s.Xruns() != 0 {
						t.Fatalf("gap of %d ms at %d s + %d ms: err = %v, %d xruns", gap, tt.from, at, err, s.Xruns())
					}
				}
			}
		})
	}
}

func TestShortfallCountsWhatWaits(t *testing.T) {
	// Delivered has the frames unread at the end of the window, so that it and Expected
	// give the rate of the device and not that of a consumer that is falling behind.
	s, r, buf := newShortfallRing(t, shortfallPeriod, 100, shortOffset)
	var err error
	for begin := r.c.now; err == nil && r.c.now-begin < 60*nsPerSec; r.c.now += 40 * ms {
		_, err = s.Read(buf)
	}
	se, ok := errors.AsType[*ShortfallError](err)
	if !ok {
		t.Fatalf("err = %v, want *ShortfallError", err)
	}
	if got, want := float64(se.Delivered)/float64(se.Expected), float64(r.rate())/shortfallRate; math.Abs(got-want) > 0.02 {
		t.Errorf("Delivered / Expected = %d / %d = %.2f, want the %.2f of the device", se.Delivered, se.Expected, got, want)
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

func TestShortfallWindowMovesOn(t *testing.T) {
	// 20 s of healthy capture, then a device that drops to 0.65 x real time. A window that
	// kept growing would dilute the slow phase with the healthy 20 s and need about 8 s to
	// flag.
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

// TestShortfallWindowMovesOnAcrossOverruns is the same for the runs that overruns ended,
// and for the slack their stops add.
func TestShortfallWindowMovesOnAcrossOverruns(t *testing.T) {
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
	// flags only when it is more than 11% short.
	for _, tc := range []struct {
		name     string
		num, den int64
		wantFlag bool
	}{
		{"10.5% short is inside", 895, 1000, false},
		{"11.5% short is outside", 885, 1000, true},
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
	if _, err := s.Read(buf); err != nil {
		t.Fatalf("Read = %v, want the error only once the device goes on", err)
	}
	_, err := s.Read(buf)
	se, ok := errors.AsType[*ShortfallError](err)
	if !ok {
		t.Fatalf("Read after a %s gap = %v, want *ShortfallError", gap, err)
	}
	if want := int64(gap/time.Second) * shortfallRate; se.Expected != want {
		t.Errorf("Expected = %d, want %d", se.Expected, want)
	}
}
