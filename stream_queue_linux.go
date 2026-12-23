//go:build linux

package capture

// queueCreep is the divisor of the creep of the queue estimate (see noteQueue): 1000
// ppm, the allowance for a device crystal that runs slower than the host's.
const queueCreep = 1000

// QueuedFrames returns an estimate of the frames the device had captured that the
// last successful Read left in the buffer when it returned. The first frame that
// Read returned was captured n + QueuedFrames() frames at the negotiated rate
// before Read returned, so a caller that notes the time right after Read returns
// can date what it read. It is 0 while the caller keeps up, and counts a backlog
// down as the caller drains it. Like LostFrames it may be called from any
// goroutine, and it reports the last Read that returned frames. It works on Linux
// only: on Windows it returns 0.
//
// The number is inferred from the times Reads return, because the kernel reports
// the buffer level only to a query that can itself stop a full stream; it is taken
// from the kernel at the first Read, after each recovery, and about once a second. It
// can be off by a period, the step in which some drivers report their position, and by
// the best wake-up latency. A pause longer than the buffer reads as the buffer. When
// the device stops delivering without an error yet, that time reads as queued until the
// stream recovers or for about a second after delivery goes on. Time the system spends
// suspended is not counted, so the frames of a Read that a suspend interrupted, and on
// a device that resumes in place the audio still in the buffer, were captured before
// the suspend and their dates come out late by the length of the suspend. The time from
// the microphone to the buffer is not included.
func (s *Stream) QueuedFrames() int { return int(s.queued.Load()) }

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
