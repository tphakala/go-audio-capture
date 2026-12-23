//go:build linux

package capture

import "time"

// Queue estimate parameters. See noteQueue.
const (
	// queueCreep is the divisor of the creep: 1000 ppm, the allowance for a
	// device crystal that runs slower than the host's.
	queueCreep = 1000
	// queueCreepStale is the divisor once a backlog is stale: 5%, 50 ms per second.
	queueCreepStale = 20
	// queueStaleAfter is how long a backlog is believed without draining: a reader
	// that keeps up drains it, and one that does not overruns.
	queueStaleAfter = 30 * int64(time.Second)
)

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
// from the kernel at the first Read and after each recovery. It can be off by the
// step in which the driver reports its position (up to a period on some drivers)
// and by the best wake-up latency. A backlog that persists is under-reported by
// about 1 ms per second for 30 s and then let go at 50 ms per second. A pause
// longer than the buffer reads as the buffer. When the device stops delivering
// without an error yet, that time reads as queued until the stream recovers or for
// up to about 30 s plus 20 times the buffer (about 70 s for the default 2 s). Time
// the system spends suspended is not counted, so the frames of a Read that a
// suspend interrupted, and on a device that resumes in place the audio still in
// the buffer, were captured before the suspend and their dates come out late by
// the length of the suspend. The time from the microphone to the buffer is not
// included.
func (s *Stream) QueuedFrames() int { return int(s.queued.Load()) }

// askUnread returns the frames one STATUS finds unread, or 0 when it fails. It
// runs only at the first read of an epoch. READI_FRAMES' own pointer update would
// already have raised an overrun due at its entry, and the read just took n
// frames, so this STATUS can raise one only if the ring refilled to the buffer
// since (a pause, or a first read of a few frames landing almost exactly a buffer
// late), at most a period before the next interrupt would.
func (s *Stream) askUnread() int64 {
	st, err := s.pcm.Status()
	if err != nil {
		return 0
	}
	return max(st.Avail, 0)
}

// noteQueue updates the queue estimate after a successful ReadI that returned n
// frames at returned (CLOCK_MONOTONIC_RAW). unread is what STATUS found unread
// for this read, or -1 when it was not asked.
//
// Between measurements the estimate is a lower envelope of return times. A
// blocking READI_FRAMES copies until every requested frame is in and waits only
// once the ring is empty, so the newest frame it returned reached the ring no
// later than its return. The queue therefore grows by the time since the last
// estimate and falls by the frames returned, and a read that finds the ring empty
// floors it at 0, which re-anchors it. It is held in nanoseconds of audio so the
// recurrence stays in int64 on 32-bit builds.
//
// The creep takes 1000 ppm of the elapsed time off, so a device up to that much
// slower than the host does not build a phantom backlog; once a backlog has been
// reported for 30 s without a break the creep rises to 5%, which bounds a phantom
// from a faster drift or a delivery gap. Both subtracted terms are rounded up, so
// rounding can only under-report: truncation adds up to a drift over many small
// reads. The estimate never exceeds the buffer, which a capture ring cannot hold
// more than without an overrun.
func (s *Stream) noteQueue(returned int64, n int, unread int64) {
	bufferNs := nsIn(int64(s.cfg.BufferFrames), s.cfg.Rate)
	var q int64
	if unread >= 0 {
		// Clamped in frames first: a raw count above the buffer could overflow the
		// conversion. Dated after STATUS, so a pause before its snapshot is counted
		// once, and one after it is lost (under-reported until the reader catches up)
		// rather than over-reported until the creep removes it.
		q, returned = nsIn(min(unread, int64(s.cfg.BufferFrames)), s.cfg.Rate), rawNow()
	} else {
		el := returned - s.qAt
		div := int64(queueCreep)
		if s.qNs > 0 && returned-s.qSince >= queueStaleAfter {
			div = queueCreepStale
		}
		creep := (el + div - 1) / div
		q = min(max(s.qNs+el-creep-nsInCeil(int64(n), s.cfg.Rate), 0), bufferNs)
	}
	if q > 0 && (unread >= 0 || s.qNs == 0) {
		s.qSince = returned // a backlog's age counts from the first Read that reports it
	}
	s.qAt, s.qNs = returned, q
	s.queued.Store(framesIn(q, s.cfg.Rate))
}
