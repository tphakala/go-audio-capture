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
	c         *fakeClock
	started   int64 // START, where both pointers were zero; 0 before it
	read      int64 // frames returned since then
	stopped   int64 // when the stream stopped; 0 while it runs
	stopErr   error // what ReadI returns once stopped: EPIPE or ESTRPIPE
	stalled   int64 // from when the device is silent although the stream runs; 0 is never
	restamped bool  // a suspend overwrote the time of an earlier overrun
	sleptThen int64 // what the system had slept when a suspend stopped the stream

	inStart    func()                 // happens between the device's start and the return of Start
	lateBy     int64                  // the next successful ReadI returns this much later than its copy
	sleepBy    int64                  // the system suspends for this long during the next successful ReadI
	restartFor int64                  // the next Recover returns this long after START
	silentIn   int64                  // the device goes silent this long after the next restart, or start by a Read
	statusIn   int                    // which of the next Status calls is late; 0 is none
	statusLate int64                  // it returns this much later than its snapshot
	resumes    bool                   // Recover resumes a suspend in place: the ring survives
	stamp      func(stop int64) int64 // what trigger_tstamp reports for a stop; nil is the stop itself
	statusErr  error
	rateOffset int64 // the device captures this many frames per second more than the nominal rate
	startLag   int64 // the device captures its first frame this long after a restart
	stepped    bool  // a suspend leaves the pointer at the last whole period, as a real driver does
	gapAt      int64 // the device captures nothing from here
	gapFor     int64 // for this long, and goes on without an error
}

// missed is how much of the gap is over at t.
func (r *ringPCM) missed(t int64) int64 { return min(max(t-max(r.gapAt, r.started), 0), r.gapFor) }

// ready is when the device has captured frames since START.
func (r *ringPCM) ready(frames int64) int64 {
	t := r.started + (frames*nsPerSec+r.rate()-1)/r.rate()
	if r.gapFor != 0 && t > r.gapAt {
		t += r.gapFor - max(r.started-r.gapAt, 0)
	}
	return t
}

// rate is the rate the device really captures at.
func (r *ringPCM) rate() int64 { return shortfallRate + r.rateOffset }

// ring is the buffer Negotiate granted, in frames.
func (r *ringPCM) ring() int64 { return int64(r.gotBuffer) }

// ringFrames is the ring of newRingStream (960 x 4 at 48 kHz).
const ringFrames = 4 * shortfallPeriod

// readTimeout is what READI_FRAMES waits for a silent device: 1.1 buffers, at
// least 100 ms.
func (r *ringPCM) readTimeout() int64 { return max(nsIn(r.ring(), shortfallRate)*11/10, 100*ms) }

// end is the time up to which the device has captured.
func (r *ringPCM) end() int64 {
	switch {
	case r.stopped != 0:
		return r.stopped
	case r.stalled != 0 && r.stalled < r.c.now:
		return r.stalled
	}
	return r.c.now
}

// slept is what the system had slept at end.
func (r *ringPCM) slept() int64 {
	if r.stopped != 0 && errors.Is(r.stopErr, unix.ESTRPIPE) {
		return r.sleptThen
	}
	return r.c.slept
}

func (r *ringPCM) avail() int64 {
	return framesIn(r.end()-r.started-r.missed(r.end()), int(r.rate())) - r.read
}

// update stops the stream at the moment the ring filled, as a period interrupt
// would have.
func (r *ringPCM) update() {
	if r.stopped == 0 && r.avail() >= r.ring() {
		r.stopped = min(r.ready(r.read+r.ring()), r.c.now)
		r.stopErr = unix.EPIPE
	}
}

// suspend is a system suspend, which also suspends and stamps a stream that an
// overrun had stopped.
func (r *ringPCM) suspend() {
	r.update()
	if r.stopped == 0 {
		r.stopped, r.sleptThen = r.end(), r.c.slept
	} else {
		r.restamped = true
	}
	r.stopErr = unix.ESTRPIPE
}

func (r *ringPCM) restart() {
	r.started, r.read, r.stopped, r.stalled, r.restamped = r.c.now+r.startLag, 0, 0, 0, false
}

func (r *ringPCM) Start() error {
	r.c.now += 1000 // the device starts after the call did
	r.restart()
	if r.inStart != nil {
		r.inStart()
	}
	return nil
}

func (r *ringPCM) ReadI(_ []byte, frames int) (int, error) {
	r.c.now += 1000 // a system call takes time, so no two events share a stamp
	if r.started == 0 {
		if int64(frames) <= r.ring() {
			// Below start_threshold the read waits for a START that never comes, and
			// wait_for_avail times out with EIO (pcm_lib.c).
			r.c.now += r.readTimeout()
			return 0, unix.EIO
		}
		r.restart() // a read past start_threshold starts a prepared stream
		if r.silentIn != 0 {
			r.stalled, r.silentIn = r.c.now+r.silentIn, 0
		}
		if r.inStart != nil {
			r.c.now += 2 * ms
			r.inStart() // the freezer's signal ends the wait
			n := r.avail()
			r.read += n
			return int(n), nil
		}
	}
	r.update()
	if r.stopped != 0 {
		return 0, r.stopErr
	}
	// As __snd_pcm_lib_xfer does it: copy what is there, sleep until a period more is, or
	// the rest that is needed, and go on. The device wakes the reader at the end of a period.
	// What came after the last copy stays in the ring when the wait times out, and frames
	// that were copied are a short success.
	n, period := min(r.avail(), int64(frames)), int64(r.gotPeriodFrames)
	for n < int64(frames) {
		need := min(int64(frames)-n, period)
		wake := max(r.ready((r.read+n+need+period-1)/period*period), r.c.now)
		if r.stalled != 0 && wake > r.stalled || wake-r.c.now > r.readTimeout() {
			r.c.now += r.readTimeout()
			break
		}
		r.c.now = wake
		n = min(r.avail(), int64(frames))
	}
	if n == 0 {
		return 0, unix.EIO
	}
	if r.lateBy != 0 || r.sleepBy != 0 { // the signal that stops the process also ends the wait
		n = (n + 1) / 2
	}
	r.read += n
	if r.sleepBy != 0 {
		r.suspend()
		r.c.slept += r.sleepBy
		r.sleepBy = 0
	}
	r.c.now += r.lateBy
	r.lateBy = 0
	return int(n), nil
}

func (r *ringPCM) Recover(error) error {
	r.c.now += ms // the restart takes time too
	if r.resumes && errors.Is(r.stopErr, unix.ESTRPIPE) && r.stopped != 0 && !r.restamped {
		// The device did not capture while stopped; move its origin past the gap.
		r.started += r.c.now - r.stopped
		r.stopped = 0
		return nil
	}
	r.restart()
	if r.silentIn != 0 {
		r.stalled = r.c.now + r.silentIn
	}
	r.c.now += 1000 + r.restartFor // START returns after it has stamped the time
	r.restartFor, r.silentIn = 0, 0
	return nil
}

func (r *ringPCM) Status() (alsa.Status, error) {
	r.statuses++
	if r.statusErr != nil {
		return alsa.Status{}, r.statusErr
	}
	r.update()
	st := alsa.Status{Running: r.stopped == 0, Avail: r.avail(), Trigger: r.started}
	if r.stepped && r.stopped != 0 && errors.Is(r.stopErr, unix.ESTRPIPE) {
		st.Avail = max(st.Avail-(r.read+st.Avail)%int64(r.gotPeriodFrames), 0)
	}
	switch {
	case r.restamped:
		st.Trigger = 0
	case r.stopped != 0 && r.stamp != nil:
		st.Trigger = r.stamp(r.stopped)
	case r.stopped != 0:
		st.Trigger = r.stopped
	}
	if r.statusIn > 0 {
		r.statusIn--
		if r.statusIn == 0 {
			r.c.now += r.statusLate
		}
	}
	return st, nil
}

// newRingStream opens and starts a stream of 960 x 4 at 48 kHz on a fresh ringPCM and a
// fake clock.
func newRingStream(t *testing.T) (*Stream, *ringPCM) {
	t.Helper()
	s, r, _ := newShortfallRing(t, shortfallPeriod, 4, 0)
	return s, r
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
// Start at the nominal rate. Where the kernel does not say when capture stopped,
// or the process is paused while the loss is being taken, the count may be off by a
// period for that gap.
func TestLostFramesKeepsTheTimeline(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	for stream := range 8000 {
		s, r := newRingStream(t)
		begin, sleptBefore := r.started, r.c.slept
		exact := stream%2 == 0
		if !exact {
			switch rng.IntN(3) {
			case 0: // latched at START
				r.stamp = func(int64) int64 { return r.started }
			case 1: // on another clock
				r.stamp = func(stop int64) int64 { return stop + 1<<60 }
			}
		}
		var delivered, recoveries, short, over, allowed int64
		for range 60 {
			if rng.IntN(4) == 0 { // a second overrun before the first one's data arrives
				r.restartFor = 100 * ms
			}
			event := rng.IntN(6)
			if r.stalled != 0 {
				event = -1
			}
			switch event {
			case 0: // the consumer is away, for up to three buffers
				r.c.now += rng.Int64N(240 * ms)
			case 1: // the process is paused inside ReadI after the copy
				r.lateBy = 1 + rng.Int64N(240*ms)
			case 2:
				r.update()
				if exact && r.stopped != 0 {
					break // the suspend would hide when the overrun was
				}
				r.suspend()
				r.c.slept += rng.Int64N(10 * nsPerSec)
				r.resumes = rng.IntN(2) == 0
			case 3: // the process is paused around one of the clock reads
				if !exact {
					r.c.pauseIn, r.c.pauseFor = 1+rng.IntN(12), rng.Int64N(240*ms)
					r.statusIn, r.statusLate = 1+rng.IntN(3), rng.Int64N(240*ms)
				}
			case 4: // a system suspend during the read
				r.sleepBy = 1 + rng.Int64N(10*nsPerSec)
			case 5: // the device goes silent, until a restart or again soon after it
				r.update()
				if !exact && r.stopped == 0 {
					r.stalled, r.silentIn = r.c.now, rng.Int64N(2)*(21*ms+rng.Int64N(40*ms)) // a period comes first, or it is a second stall
				}
			}
			before := s.Xruns()
			delivered += mustRead(t, s, make([]byte, 2*(1+rng.IntN(1920))))
			events := int64(s.Xruns() - before)
			recoveries += events
			if !exact {
				allowed += events * shortfallPeriod // STATUS and the clock may be that far apart
			}
			r.update()
			if r.stalled != 0 || !exact && r.stopped != 0 {
				continue // how far this gap is counted shows only once it has ended
			}
			want := framesIn(r.end()-begin+r.slept()-sleptBefore, shortfallRate)
			diff := delivered + int64(s.LostFrames()) + r.avail() - want
			// Each recovery rounds its times to whole frames.
			rounding := 3*recoveries + 1
			if diff > over+rounding+allowed || diff < short-rounding-allowed {
				t.Fatalf("stream %d after %d recoveries: delivered %d + lost %d + unread %d is %+d off, was %+d", stream, recoveries, delivered, s.LostFrames(), r.avail(), diff, short)
			}
			if !exact {
				short, over, allowed = min(diff, 0), max(diff, 0), 0
			}
		}
	}
}

// TestLostFramesWithoutAStopTime covers the gaps where the kernel does not say
// when delivery broke. The estimate then counts from the last position that is known, so
// it does not matter how much waited in the ring.
func TestLostFramesWithoutAStopTime(t *testing.T) {
	overrun := func(r *ringPCM, _ func()) { r.c.now += 300 * ms }
	latched := func(r *ringPCM) { r.stamp = func(int64) int64 { return r.started } }
	for _, tt := range []struct {
		name  string
		setup func(r *ringPCM)
		gap   func(r *ringPCM, read func())
	}{
		{"stamp latched at START", latched, overrun},
		{"stamp on another clock", func(r *ringPCM) { r.stamp = func(stop int64) int64 { return stop + 1<<60 } }, overrun},
		{"STATUS fails", func(r *ringPCM) { r.statusErr = unix.EIO }, overrun},
		{"stall", func(*ringPCM) {}, func(r *ringPCM, _ func()) { r.stalled = r.c.now }},
		{"stamp latched, short read", latched, func(r *ringPCM, read func()) {
			r.lateBy = 1
			read()
			r.c.now += 300 * ms
		}},
		{"stamp latched, reader behind", latched, func(r *ringPCM, read func()) {
			r.c.now += 60 * ms
			read()
			r.c.now += 45 * ms
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, r := newRingStream(t)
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
			if got := delivered + int64(s.LostFrames()); got < want-10 || got > want+10 {
				t.Errorf("delivered %d + lost %d = %d, want %d", delivered, s.LostFrames(), got, want)
			}
		})
	}
}

// TestLostFramesOfAStallAtTheStart has a device that goes silent before the first Read has
// returned. A Read that this cuts short returns only after the read timeout, and one that
// comes late finds enough frames all the same. Either way STATUS then gives a position after
// a silence, which is lost as well.
func TestLostFramesOfAStallAtTheStart(t *testing.T) {
	for _, tt := range []struct {
		name   string
		start  bool
		frames int
		away   int64 // until the first Read
	}{
		{"first Read cut short", true, ringFrames, 0},
		{"first Read cut short, without Start", false, ringFrames + 1, 0}, // more than the buffer starts the stream
		{"first Read late but full", true, shortfallPeriod, nsPerSec},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for silent := 25 * ms; silent < 79*ms; silent += 6 * ms {
				r := &ringPCM{c: withFakeClock(t)}
				s := openLifecycleStream(t, r)
				if tt.start {
					if err := s.Start(); err != nil {
						t.Fatal(err)
					}
					r.stalled = r.c.now + silent
				} else {
					r.silentIn = silent
				}
				buf := make([]byte, tt.frames*s.frameBytes)
				begin := r.c.now
				r.c.now += tt.away
				var delivered int64
				for reads := 0; reads < 8 && s.Xruns() == 0; reads++ {
					delivered += mustRead(t, s, buf)
				}
				lost := int64(s.LostFrames())
				if diff := delivered + lost + r.avail() - framesIn(r.c.now-begin, shortfallRate); s.Xruns() != 1 || diff > 10 || diff < -10 {
					t.Errorf("silent after %d ms: %d xruns, delivered %d + lost %d is %+d frames off", silent/ms, s.Xruns(), delivered, lost, diff)
				}
			}
		})
	}
}

// TestLostFramesWhenTheCheckFindsTheOverrun has the process pause in a ReadI at the end of
// a half window, with 1 s of audio in the ring. STATUS then finds the stream stopped, at a
// time the driver does not tell, before a ReadI returns EPIPE.
func TestLostFramesWhenTheCheckFindsTheOverrun(t *testing.T) {
	s, r, buf := newShortfallRing(t, shortfallPeriod, 100, 0)
	begin := r.started
	r.stamp = func(int64) int64 { return begin } // latched at START
	var delivered int64
	for next := r.c.now + nsPerSec; r.c.now < begin+10*nsPerSec; next += 20 * ms {
		r.c.now = max(r.c.now, next)
		delivered += mustRead(t, s, buf)
	}
	asked := r.statuses
	for r.statuses == asked { // each of these Reads would end the half window
		r.lateBy = 1500 * ms
		delivered += mustRead(t, s, buf)
	}
	delivered += mustRead(t, s, buf)
	lost := int64(s.LostFrames())
	if diff := delivered + lost + r.avail() - framesIn(r.c.now-begin, shortfallRate); s.Xruns() != 1 || diff > 10 || diff < -shortfallPeriod-10 {
		t.Errorf("%d xruns, delivered %d + lost %d is %+d frames off", s.Xruns(), delivered, lost, diff)
	}
}

// TestLostFramesAfterALongRun has a device whose clock is 500 ppm off: 0.3 s in ten minutes,
// which must not count when a stall follows.
func TestLostFramesAfterALongRun(t *testing.T) {
	for _, offset := range []int64{-24, 24} {
		s, r, buf := newShortfallRing(t, shortfallPeriod, 100, offset)
		if err := readFor(r.c, s, buf, 10*time.Minute); err != nil {
			t.Fatal(err)
		}
		r.stalled = r.c.now
		silent := r.c.now
		mustRead(t, s, buf)
		want := framesIn(r.started-silent, shortfallRate)
		if lost := int64(s.LostFrames()); s.Xruns() != 1 || lost < want-shortfallPeriod || lost > want+shortfallPeriod {
			t.Errorf("%+d frames/s: %d xruns, %d frames lost, want one of %d", offset, s.Xruns(), lost, want)
		}
	}
}

// TestLostFramesFromTheFirstFrame covers the first gap of a stream, where no Read
// has fixed a point on the timeline yet, or none but the one that started it.
func TestLostFramesFromTheFirstFrame(t *testing.T) {
	pause := func(r *ringPCM) { r.c.now += 1500 * ms }
	suspend := func(r *ringPCM) {
		r.c.now += ms
		r.suspend()
		r.c.slept += 10 * nsPerSec
	}
	for _, tt := range []struct {
		name    string
		latched bool             // the stop is stamped with the time of START
		noStart bool             // the first Read starts the stream
		inStart func(r *ringPCM) // what happens before the call that starts it returns
	}{
		{name: "plain"},
		{name: "paused in Start", inStart: pause},
		{name: "paused in Start, stamp latched", latched: true, inStart: pause},
		{name: "suspended in Start", inStart: suspend},
		{name: "silent from Start", inStart: func(r *ringPCM) { r.stalled = r.c.now }},
		{name: "Read without Start", noStart: true},
		{name: "Read without Start, stamp latched", latched: true, noStart: true},
		{name: "suspended in a Read without Start", noStart: true, inStart: suspend},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := &ringPCM{c: withFakeClock(t)}
			s := openLifecycleStream(t, r)
			sleptBefore := r.c.slept
			var delivered int64
			if tt.latched {
				r.stamp = func(int64) int64 { return r.started }
			}
			if tt.inStart != nil {
				r.inStart = func() { tt.inStart(r) }
			}
			if tt.noStart {
				delivered = mustRead(t, s, make([]byte, (ringFrames+1)*s.frameBytes))
			} else if err := s.Start(); err != nil {
				t.Fatalf("Start: %v", err)
			}
			begin := r.started
			r.c.now += 300 * ms
			delivered += mustRead(t, s, make([]byte, shortfallPeriod*s.frameBytes))
			want := framesIn(r.c.now-begin+r.c.slept-sleptBefore, shortfallRate)
			if got := delivered + int64(s.LostFrames()); got < want-ms*shortfallRate/nsPerSec-5 || got > want+5 {
				t.Errorf("delivered %d + lost %d = %d, want %d", delivered, s.LostFrames(), got, want)
			}
		})
	}
}

// TestClocks pins which clocks the estimates read: trigger_tstamp is on
// CLOCK_MONOTONIC, only CLOCK_BOOTTIME goes on in a system suspend, and the queue
// estimate reads CLOCK_MONOTONIC_RAW, which NTP does not slew.
func TestClocks(t *testing.T) {
	read := func(id int32) int64 {
		var ts unix.Timespec
		if err := unix.ClockGettime(id, &ts); err != nil {
			t.Fatalf("ClockGettime(%d): %v", id, err)
		}
		return ts.Nano()
	}
	before := read(unix.CLOCK_MONOTONIC)
	now := monoNow()
	if after := read(unix.CLOCK_MONOTONIC); now < before || now > after {
		t.Errorf("monoNow = %d, want CLOCK_MONOTONIC, between %d and %d", now, before, after)
	}
	mono := read(unix.CLOCK_MONOTONIC)
	slept := sleepTime()
	// The reads of mono and boot enclose those of sleepTime, so a slow run only
	// widens the bound.
	if most := read(unix.CLOCK_BOOTTIME) - mono; slept < 0 || slept > most {
		t.Errorf("sleepTime = %d, want at most %d and not negative", slept, most)
	}
	withFakeClock(t).slept = 5 * nsPerSec
	if got := sleepTime(); got != 5*nsPerSec {
		t.Errorf("sleepTime = %d with CLOCK_BOOTTIME 5 s ahead of CLOCK_MONOTONIC, want %d", got, 5*nsPerSec)
	}
	// A live comparison cannot tell CLOCK_MONOTONIC from CLOCK_MONOTONIC_RAW on a
	// host whose frequency NTP does not adjust, so ask the seam which clock it gets.
	var asked int32 = -1
	clockNow = func(id int32) int64 { asked = id; return 0 }
	rawNow()
	if asked != unix.CLOCK_MONOTONIC_RAW {
		t.Errorf("rawNow reads clock %d, want CLOCK_MONOTONIC_RAW (%d)", asked, unix.CLOCK_MONOTONIC_RAW)
	}
	// Read dates the estimate on it too: the first Read at its return and after
	// its STATUS, a steady Read at its return.
	s, _ := newRingStream(t)
	fake, raws := clockNow, 0
	clockNow = func(id int32) int64 {
		if id == unix.CLOCK_MONOTONIC_RAW {
			raws++
		}
		return fake(id)
	}
	buf := make([]byte, shortfallPeriod*s.frameBytes)
	for i, want := range []int{2, 1} {
		raws = 0
		mustRead(t, s, buf)
		if raws < want {
			t.Errorf("Read %d read CLOCK_MONOTONIC_RAW %d times, want at least %d", i+1, raws, want)
		}
	}
}

func TestLostFramesIgnoresFailedAndUnstartedReads(t *testing.T) {
	c := withFakeClock(t)
	fails, each := 0, int64(0) // how many reads fail next, and how long each takes
	f := &fakePCM{readFn: func() (int, error) {
		if fails > 0 {
			fails--
			c.now += each
			return 0, unix.EPIPE
		}
		return 480, nil
	}}
	s := openLifecycleStream(t, f)
	buf := make([]byte, 480*2)
	// Nothing was being captured before Start, so a recovery there loses nothing.
	// The recovery starts the stream, so the next one is a gap like any other.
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
	fails, each = maxRecoveriesWithoutData+1, 100*ms
	if _, err := s.Read(buf); err == nil {
		t.Fatal("Read = nil error, want a stall")
	}
	if got := s.LostFrames(); got != 0 {
		t.Errorf("LostFrames = %d after a failed Read, want 0", got)
	}
}

// TestPausedProcessIsAnOverrunNotAShortfall pins a partial READI_FRAMES that
// returns only when the paused process runs again (SIGSTOP, the freezer), past the
// end of the shortfall window. The stream has stopped with an overrun by then,
// which the next Read recovers.
func TestPausedProcessIsAnOverrunNotAShortfall(t *testing.T) {
	s, r := newRingStream(t)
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
