//go:build linux

package capture

import (
	"math/rand/v2"
	"testing"

	"golang.org/x/sys/unix"
)

// TestQueuedFramesFollowsTheRing runs random streams on ringPCM and compares
// QueuedFrames after every Read with what the ring really holds. Each stream has
// a device up to 1000 ppm off the nominal rate either way; some have a STATUS
// that fails, some are read without Start (the first Read times out and its
// recovery starts the stream), the others start late. Each Read meets one random
// event: the caller away (past the buffer at times), a Read returning late, a
// suspend between Reads or during one, a slow restart, or a STATUS returning late.
//
// The estimate must never be negative, above the buffer or more than a rounding
// frame or two above the truth. It must also not fall below the truth by more
// than the creep allows since the last exact point (1000 ppm, doubled for a fast
// device): a Read that found the ring empty, or the first Read of an epoch,
// which takes STATUS's count unless STATUS failed or returned late. Stalls are
// left out: a silent device breaks the nominal-rate assumption by design, and a
// stall's recovery seeds through the same countLost path as an overrun.
func TestQueuedFramesFollowsTheRing(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	for stream := range 1000 {
		r := &ringPCM{c: withFakeClock(t)}
		r.rateOffset = rng.Int64N(97) - 48
		blind := stream%8 == 7 // STATUS fails, so nothing is exact but a read that caught up
		if blind {
			r.statusErr = unix.EIO
		}
		s := openLifecycleStream(t, r)
		if stream%8 == 3 {
			r.restartFor = rng.Int64N(60 * ms) // no Start: the recovery of the first Read starts it
		} else if err := s.Start(); err != nil {
			t.Fatal(err)
		} else {
			r.c.now += rng.Int64N(70 * ms) // a late first Read
		}
		if rng.IntN(4) == 0 {
			// Paused right after the first Read's second clock read, its return, and
			// before its STATUS: the pause must be counted once.
			r.c.pauseIn, r.c.pauseFor = 2, rng.Int64N(60*ms)
		}
		exactAt := int64(-1)
		epoch := true
		for i := range 150 {
			switch rng.IntN(7) {
			case 0:
				r.c.now += rng.Int64N(120 * ms)
			case 1:
				r.lateBy = 1 + rng.Int64N(120*ms)
			case 2:
				r.c.now += rng.Int64N(60 * ms)
				r.update()
				if r.stopped == 0 {
					r.suspend()
					r.c.slept += rng.Int64N(10 * nsPerSec)
					r.resumes = rng.IntN(2) == 0
				}
			case 3:
				r.restartFor = rng.Int64N(60 * ms)
			case 4:
				r.statusIn, r.statusLate = 1+rng.IntN(2), rng.Int64N(60*ms)
			case 5:
				r.sleepBy = 1 + rng.Int64N(10*nsPerSec)
				r.resumes = rng.IntN(2) == 0
			}
			late := r.statusIn > 0
			before := s.Xruns()
			mustRead(t, s, make([]byte, 2*(1+rng.IntN(1920))))
			if s.Xruns() != before {
				epoch = true
			}
			r.update()
			truth := r.avail()
			if r.stopped != 0 && truth > ringFrames {
				truth = ringFrames
			}
			q := int64(s.QueuedFrames())
			late = late && r.statusIn == 0 // a STATUS during this read returned late
			r.statusIn = 0
			switch {
			case truth == 0 || epoch && !blind && !late:
				exactAt = r.c.now // what STATUS said, or the reader caught up
			case epoch || late:
				exactAt = -1 // a STATUS that failed or came late says too little
			}
			epoch = false
			low := int64(0)
			if exactAt >= 0 {
				low = truth - framesIn(2*(r.c.now-exactAt)/1000, shortfallRate) - 2
			}
			if q < 0 || q > ringFrames || q > truth+2 || q < low {
				t.Fatalf("stream %d read %d (offset %d): QueuedFrames = %d, ring holds %d, want at least %d", stream, i, r.rateOffset, q, truth, low)
			}
		}
	}
}

func TestQueuedFramesOverLongRuns(t *testing.T) {
	for _, tt := range []struct {
		name  string
		away  int64 // once, after the first Read
		every int64 // how long the consumer then takes per period of 20 ms
		rate  int64 // the device's, off the nominal one
	}{
		{"a backlog that lasts", 1500 * ms, 20 * ms, 0},
		{"a small backlog that lasts", 150 * ms, 20 * ms, 0},
		{"a consumer slightly too slow by its own clock", 0, 20 * ms * 10009 / 10000, 0},
		{"a device slower than the creep allows", 0, 0, -72}, // 1500 ppm
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, r, buf := newShortfallRing(t, shortfallPeriod, 100, tt.rate)
			mustRead(t, s, buf)
			r.c.now += tt.away
			for i, begin := int64(1), r.c.now; i <= 60_000; i++ {
				mustRead(t, s, buf)
				// Up to 1000 ppm of a second are off either way in between.
				if q, truth := int64(s.QueuedFrames()), r.avail(); q > truth+framesIn(2*ms, shortfallRate) || q < truth-framesIn(2*ms, shortfallRate) {
					t.Fatalf("after %d s: QueuedFrames = %d, ring holds %d", i/50, q, truth)
				}
				r.c.now = max(r.c.now, begin+i*tt.every)
			}
			if r.statuses > 1202 {
				t.Errorf("STATUS asked %d times in 1200 s, want the first Read and one per second", r.statuses)
			}
		})
	}
	t.Run("a new backlog after a long run", func(t *testing.T) {
		s, r := newRingStream(t)
		buf := make([]byte, shortfallPeriod*s.frameBytes)
		begin := r.c.now
		for r.c.now-begin < 40*nsPerSec {
			mustRead(t, s, buf)
		}
		for range 2 {
			// The second read runs the creep over 30 ms of a backlog already reported.
			r.c.now += 30 * ms
			mustRead(t, s, buf)
			if q, truth := int64(s.QueuedFrames()), r.avail(); q < truth-5 || q > truth+2 {
				t.Errorf("QueuedFrames = %d, ring holds %d", q, truth)
			}
		}
	})
	t.Run("rounding does not add up", func(t *testing.T) {
		s, r := newRingStream(t)
		r.rateOffset = -48 // 1000 ppm slow: the creep exactly cancels it
		buf := make([]byte, s.frameBytes)
		begin := r.c.now
		var most int64
		for r.c.now-begin < 10*nsPerSec {
			mustRead(t, s, buf)
			most = max(most, int64(s.QueuedFrames())-r.avail())
		}
		if most > 1 {
			t.Errorf("QueuedFrames went %d frames above the ring over 1-frame reads, want at most 1", most)
		}
	})
}

// TestQueuedFramesSeedStaysInTheBuffer gives the first Read a STATUS count above
// the buffer, as an overrun detected late at a period interrupt can: the estimate
// must not exceed the buffer.
func TestQueuedFramesSeedStaysInTheBuffer(t *testing.T) {
	fp := &fakePCM{readFn: func() (int, error) { return shortfallPeriod, nil }}
	s, buf := newShortfallStream(t, fp, 0, 0)
	fp.avail = 10 * int64(s.cfg.BufferFrames)
	mustRead(t, s, buf)
	if got := s.QueuedFrames(); got != s.cfg.BufferFrames {
		t.Errorf("QueuedFrames = %d with STATUS reporting %d unread, want the buffer, %d", got, fp.avail, s.cfg.BufferFrames)
	}
}

// TestQueuedFramesFromAnotherGoroutine reads QueuedFrames while Read runs, so the
// race detector sees a value published without synchronization.
func TestQueuedFramesFromAnotherGoroutine(t *testing.T) {
	fp := &fakePCM{readFn: func() (int, error) { return shortfallPeriod, nil }}
	s, buf := newShortfallStream(t, fp, 0, 0)
	started, done, polled := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(polled)
		close(started) // Read waits for this, so the polls overlap it even with one P
		for {
			select {
			case <-done:
				return
			default:
				_ = s.QueuedFrames()
			}
		}
	}()
	<-started
	for range 100 {
		mustRead(t, s, buf)
	}
	close(done)
	<-polled
}
