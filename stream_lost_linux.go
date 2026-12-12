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
// error adds nothing. Like Xruns it may be called from any goroutine.
//
// The number is an estimate from the sample rate and the kernel's timestamps,
// not a count of samples. When the kernel does not say when capture stopped (a
// stall, or a driver that does not stamp the stop), it can be up to one buffer
// too low for that gap. After a suspend on a device that resumes in place, the
// frames still in the buffer are delivered first, so there the loss sits up to
// one buffer later than reported.
func (s *Stream) LostFrames() uint64 { return s.lost.Load() }

// breakPoint returns where delivery broke, before Recover discards the ring and
// the stop time with it. For an overrun or a suspend that is the stop: the kernel
// froze the unread count and stamped trigger_tstamp at the same moment.
//
// A stall has no stop (READI_FRAMES timed out on a stream that still runs), and
// the stamp can be unusable, so the fallback counts from the last successful
// ReadI: the frames it returned are all that is known to have been captured since
// it was entered. Whatever already waited in the ring at that moment is missing
// from the estimate. An unread count without a stop time still bounds that from
// below: at most rate x (now - at) of it arrived since.
func (s *Stream) breakPoint(stall bool) position {
	last := position{at: s.readAt, unread: -s.readN}
	// STATUS on a running stream moves its pointers and can raise the overrun
	// itself, and a stalled stream has nothing to tell.
	if stall || last.at == 0 {
		return last
	}
	st, err := s.pcm.Status()
	if err != nil {
		return last // Recover meets the same condition and reports it
	}
	now := monoNow()
	if s.isStop(st, now) {
		return position{at: st.Trigger, unread: st.Avail}
	}
	last.unread = max(last.unread, st.Avail-framesIn(now-last.at, s.cfg.Rate))
	return last
}

// isStop reports whether st.Trigger is the time the stream stopped. READI_FRAMES
// succeeds only on a stream that was running when it was entered, so the stop is
// later than that. An earlier stamp is the START one (HDA latches it there on
// v5.10 and v6.1), and one after now is on another clock. The return of that
// ReadI would not do as the bound: a signal (SIGSTOP, the freezer before a
// suspend) makes it return a partial count only when the process runs again, long
// after the stop.
func (s *Stream) isStop(st alsa.Status, now int64) bool {
	return !st.Running && st.Trigger > s.readAt && st.Trigger <= now
}

// countLost adds the frames lost between brk and now, after the first successful
// ReadI since, which returned n frames. The device captures at its nominal rate
// throughout, so every frame due since brk was returned, waits in the ring, or is
// lost. That holds whether the ring was reset (PREPARE) or kept (RESUME), and
// over several recoveries in one gap. The time a frame takes from the device to
// the ring is in both unread counts and cancels.
func (s *Stream) countLost(brk position, n int) {
	slept := sleepTime()
	asleep := slept - s.slept
	s.slept = slept
	if brk.at == 0 {
		return // never started, so nothing was being captured
	}
	// On a failure the unread frames count as lost; the stream is closed or gone.
	st, _ := s.pcm.Status()
	now := monoNow()
	if s.isStop(st, now) {
		// Stopped again already. The next Read counts from that same stop.
		now = st.Trigger
	}
	if lost := brk.unread + framesIn(now-brk.at+asleep, s.cfg.Rate) - int64(n) - st.Avail; lost > 0 {
		s.lost.Add(uint64(lost))
	}
}

// framesIn returns the frames a device at rate captures in ns nanoseconds. Whole
// seconds and the remainder are scaled apart: ns * rate overflows int64 after a
// few hours at 384 kHz.
func framesIn(ns int64, rate int) int64 {
	secs, rem := ns/int64(time.Second), ns%int64(time.Second)
	return secs*int64(rate) + rem*int64(rate)/int64(time.Second)
}
