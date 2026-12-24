//go:build linux

package capture

// queueCreep is the divisor of the creep of the queue estimate (see noteQueue): 1000
// ppm, the allowance for a device crystal that runs slower than the host's.
const queueCreep = 1000

// noteQueue updates the queue estimate after a successful ReadI that returned n
// frames at returned (CLOCK_MONOTONIC_RAW).
//
// Between measurements the estimate is a lower envelope of return times. A
// blocking READI_FRAMES copies until every requested frame is in and waits only
// once the ring is empty, so the newest frame it returned reached the ring no
// later than its return. The queue therefore grows by the time since the last
// estimate and falls by the frames returned, and a read that finds the ring empty
// floors it at 0, which re-anchors it. It is held in nanoseconds of audio so the
// recurrence stays in int64 on 32-bit builds.
//
// The creep takes 1000 ppm of the elapsed time off, so that a device up to that much
// slower than the host reads as 0 while the caller keeps up. A faster drift, a gap in
// delivery and a backlog that builds up more slowly than that show in the next STATUS
// (see checkShortfall). Both subtracted terms are rounded up, so rounding can only
// under-report: truncation adds up to a drift over many small reads. The estimate never exceeds the buffer, which a capture ring
// cannot hold more than without an overrun.
func (s *Stream) noteQueue(returned int64, n int) {
	el := returned - s.qAt
	creep := (el + queueCreep - 1) / queueCreep
	s.storeQueue(returned, s.qNs+el-creep-nsInCeil(int64(n), s.cfg.Rate))
}

// setQueue sets the estimate to what STATUS found unread.
func (s *Stream) setQueue(unread int64) {
	// Clamped in frames first: a raw count above the buffer could overflow the
	// conversion. Dated after STATUS, so a pause before its snapshot is counted once,
	// and one after it is lost (under-reported until the reader catches up) rather than
	// over-reported until the creep removes it.
	s.storeQueue(rawNow(), nsIn(min(unread, int64(s.cfg.BufferFrames)), s.cfg.Rate))
}

// storeQueue publishes the estimate q, in ns of audio, as of at.
func (s *Stream) storeQueue(at, q int64) {
	s.qAt, s.qNs = at, min(max(q, 0), nsIn(int64(s.cfg.BufferFrames), s.cfg.Rate))
	s.queued.Store(framesIn(s.qNs, s.cfg.Rate))
}
