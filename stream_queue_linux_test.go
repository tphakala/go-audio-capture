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
			case epoch:
				exactAt = -1 // an epoch without a good STATUS starts again from 0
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
	t.Run("a backlog that lasts is measured", func(t *testing.T) {
		// A consumer that fell 1.5 s behind and then only keeps up.
		s, r, buf := newShortfallRing(t, shortfallPeriod, 100, 0)
		mustRead(t, s, buf)
		r.c.now += 1500 * ms
		for i, begin := int64(1), r.c.now; i <= 6050; i++ {
			mustRead(t, s, buf)
			// The creep takes 1 ms per second off in between, and a window is 2 s long.
			if q, truth := int64(s.QueuedFrames()), r.avail(); q > truth+2 || q < truth-framesIn(3*ms, shortfallRate) {
				t.Fatalf("after %d s: QueuedFrames = %d, ring holds %d", i/50, q, truth)
			}
			r.c.now = max(r.c.now, begin+i*20*ms)
		}
		if r.statuses > 62 {
			t.Errorf("STATUS asked %d times in 121 s, want the first Read and one per 2 s window", r.statuses)
		}
	})
	t.Run("a phantom backlog ends", func(t *testing.T) {
		s, r := newRingStream(t)
		r.rateOffset = -72 // 1500 ppm slow: more than the creep absorbs
		buf := make([]byte, shortfallPeriod*s.frameBytes)
		begin := r.c.now
		var most int64
		for r.c.now-begin < 120*nsPerSec {
			mustRead(t, s, buf)
			most = max(most, int64(s.QueuedFrames()))
		}
		// (1500 - 1000) ppm over 30 s is 720 frames; without the STATUS after that the
		// phantom backlog keeps growing.
		if most > 760 {
			t.Errorf("largest QueuedFrames = %d, want at most 760", most)
		}
		if r.statuses > 5 {
			t.Errorf("STATUS asked %d times in 120 s, want the first Read and one per 30 s", r.statuses)
		}
	})
	t.Run("a new backlog after a long run is kept", func(t *testing.T) {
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
		if r.statuses != 1 {
			t.Errorf("STATUS asked %d times, want only at the first Read: a new backlog is not stale", r.statuses)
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
