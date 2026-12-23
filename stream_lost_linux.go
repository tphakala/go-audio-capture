//go:build linux

package capture

import (
	"time"

	"github.com/tphakala/go-audio-capture/internal/alsa"
)

// position is a point on the capture timeline: at monotonic time at, unread
// frames had been captured and not yet returned by Read. unread is negative when
// it only offsets frames returned after at.
type position struct{ at, unread int64 }

// LostFrames returns the number of frames that were never delivered because
// capture stopped and was restarted inside Read: overruns, system suspends (the
// suspended time included) and restarted stalls. It is cumulative, like Xruns,
// and is updated before the Read that recovered returns, so the difference
// between two calls around a Read is the loss just before the first frame of that
// Read. It stays at zero while nothing goes wrong, and a Read that returns an
// error adds nothing. Like Xruns it may be called from any goroutine. It works on
// Linux only: on Windows it returns 0 even when Xruns shows that audio was lost.
//
// The number is an estimate from the sample rate and the kernel's timestamps,
// not a count of samples. When it is not known when capture stopped (a stall, a driver
// that does not stamp the stop, a suspend that follows an overrun), it can be off by up
// to two periods for that gap, and it can be too low when the process is paused while
// Read counts. After a suspend on a device that resumes in place, the frames still in the
// buffer are delivered first, so there the loss sits up to one buffer later than
// reported.
func (s *Stream) LostFrames() uint64 { return s.lost.Load() }

// originAt returns the position of a stream that starts at at with an empty ring,
// taken where the ring is full: the same line, but past the START stamp and not
// past any overrun, which is what isStop needs of it.
func (s *Stream) originAt(at int64) position {
	buffer := int64(s.cfg.BufferFrames)
	return position{at: at + buffer*int64(time.Second)/int64(s.cfg.Rate), unread: buffer}
}

// breakPoint returns where delivery broke, before Recover discards the ring and
// the stop time with it. For an overrun or a suspend that is the stop: the kernel
// froze the unread count and stamped trigger_tstamp at the same moment.
//
// A stall has no stop (READI_FRAMES timed out on a stream that still runs), and
// the stamp can be unusable. Then every frame due since the last position STATUS gave
// that was not returned is lost, which is what s.run holds: no half window ends while
// the device is silent (checkShortfall). Without an open run the fallback is s.last,
// usually the entry of the last successful ReadI: the frames it returned are all that is
// known to have been captured since, and what already waited in the ring at that moment
// is missing from the estimate. stopped tells the stop from the fallback.
func (s *Stream) breakPoint(stall bool) (brk position, stopped bool) {
	// STATUS on a running stream moves its pointers and can raise the overrun
	// itself, and a stalled stream has nothing to tell. When STATUS fails, Recover
	// meets the same condition and reports it.
	if !stall && s.last.at != 0 {
		if st, err := s.pcm.Status(); err == nil && s.isStop(st, monoNow()) {
			return position{at: st.Trigger, unread: st.Avail}, true
		}
	}
	if s.run.at != 0 {
		return s.run, false
	}
	return s.last, false
}

// isStop reports whether st.Trigger is the time the stream stopped. The stream
// had not stopped before s.last (READI_FRAMES succeeds only on a stream that was
// running when it was entered; see originAt for the first one), so a new stop is
// later than that. An earlier stamp is the START one (HDA latches it there on
// v5.10 and v6.1), and one after now is on another clock. The return of that
// ReadI would not do as the bound: a process paused inside it gets its frames
// long after the stop.
func (s *Stream) isStop(st alsa.Status, now int64) bool {
	return !st.Running && st.Trigger > s.last.at && st.Trigger <= now
}

// countLost adds the frames lost between brk and now, after the first successful
// ReadI since, which returned n frames; slept is sleepTime before that ReadI. The
// device captures at its nominal rate throughout, so every frame due since brk
// was returned, waits in the ring, or is lost. That holds whether the ring was
// reset (PREPARE) or kept (RESUME), and over several recoveries in one gap. The
// time a frame takes from the device to the ring is in both unread counts and
// cancels.
//
// Every moment since Start is counted at most once: the gap ends at the position
// stored in s.last, and a stop before the next successful ReadI is counted from
// there, not from the entry of this ReadI.
//
// here is the position STATUS gave after that ReadI; at is 0 when it failed.
func (s *Stream) countLost(brk position, slept int64, n int, here position) {
	if brk.at == 0 {
		return // never started, so nothing was being captured
	}
	asleep := slept - s.slept
	s.slept = slept
	if here.at != 0 {
		s.last = here
	}
	due := brk.unread + framesIn(s.last.at-brk.at+asleep, s.cfg.Rate) - int64(n)
	s.last.unread = min(s.last.unread, due) // rounding
	s.lost.Add(uint64(due - s.last.unread))
}

// framesIn returns the frames a device at rate captures in ns nanoseconds. Whole
// seconds and the remainder are scaled apart: ns * rate overflows int64 after a
// few hours at 384 kHz.
func framesIn(ns int64, rate int) int64 {
	secs, rem := ns/int64(time.Second), ns%int64(time.Second)
	return secs*int64(rate) + rem*int64(rate)/int64(time.Second)
}

// nsIn returns how long, in nanoseconds, a device at rate takes to capture frames,
// truncated: the inverse of framesIn. Whole seconds and the remainder are scaled
// apart: frames * 1e9 overflows int64 past about 9.2e9 frames, and split, each
// product stays under 2.2e18.
func nsIn(frames int64, rate int) int64 {
	secs, rem := frames/int64(rate), frames%int64(rate)
	return secs*int64(time.Second) + rem*int64(time.Second)/int64(rate)
}

// nsInCeil is nsIn rounded up.
func nsInCeil(frames int64, rate int) int64 {
	secs, rem := frames/int64(rate), frames%int64(rate)
	return secs*int64(time.Second) + (rem*int64(time.Second)+int64(rate)-1)/int64(rate)
}
