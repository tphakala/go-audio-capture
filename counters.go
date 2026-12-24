package capture

import "sync/atomic"

// counters is what a Stream reports next to the audio. Read writes it, and any goroutine
// may read it.
type counters struct {
	xruns, lost atomic.Uint64
	queued      atomic.Int64
}

// Xruns returns how often audio was lost so far: overruns, on Linux also resumes after a
// system suspend and restarted stalls, and on Windows also gaps in what the device sent.
// LostFrames gives the length. It may be called from any goroutine.
func (s *counters) Xruns() uint64 { return s.xruns.Load() }

// LostFrames returns the number of frames that were never delivered: lost to an overrun, on
// Linux also to a system suspend (the suspended time included) or a stall that was
// restarted, and on Windows also those the device did not send. It is cumulative, like
// Xruns, which rises with it, and is updated before the Read that reports the loss returns,
// so the difference between two calls around a Read is the loss just before the first frame
// of that Read. On Windows the gap can also lie some packets back, or inside that Read.
// LostFrames stays at zero while nothing goes wrong, and a Read that returns an error adds
// nothing. It may be called from any goroutine.
//
// On Linux the number is an estimate from the sample rate and the kernel's timestamps, not a
// count of samples. When it is not known when capture stopped (a stall, a driver that does
// not stamp the stop, a suspend that follows an overrun), it can be off by up to two periods
// for that gap, and soon after Start also by the time the device took to start. It can be
// too low when the process is paused while Read counts. After a suspend on a device that
// resumes in place, the frames still in the buffer are delivered first, so there the loss
// sits up to one buffer later than reported.
//
// On Windows a jump of the device position gives the length of an overrun, exactly on USB
// Audio 2.0 and within a few ms on HD Audio. What the position does not show is found by the
// clock: overruns of USB Audio 1.0 devices, which many USB microphones are, and gaps in what
// any device sent. Such a loss is an estimate, 10 to 20 ms too long in the measurements, and
// is added within 8 packets once the caller has caught up. A short one may not be counted,
// and a caller that never catches up gets less exact numbers. What was lost before the first
// Read returned is not counted. doc/platforms.md has the limits.
func (s *counters) LostFrames() uint64 { return s.lost.Load() }

// QueuedFrames returns an estimate of the frames the device had captured that the last
// successful Read left behind when it returned. The first frame that Read returned was
// captured n + QueuedFrames() frames at the negotiated rate before Read returned, so a
// caller that notes the time right after Read returns can date what it read. It stays close
// to 0 while the caller keeps up, and counts a backlog down as the caller drains it. The
// time from the microphone to the buffer is not included. It may be called from any
// goroutine.
//
// On Linux the number is inferred from the times Reads return, because the kernel reports
// the buffer level only to a query that can itself stop a full stream; it is taken from the
// kernel at the first Read, after each recovery, and about once a second. It can be off by a
// period, the step in which some drivers report their position, and by the best wake-up
// latency. A pause longer than the buffer reads as the buffer. When the device stops
// delivering without an error yet, that time reads as queued until the stream recovers or is
// measured again after delivery goes on. Time the system spends suspended is not counted, so
// the frames of a Read that a suspend interrupted, and on a device that resumes in place the
// audio still in the buffer, were captured before the suspend and their dates come out late
// by the length of the suspend.
//
// On Windows it is inferred from the times packets arrive, because WASAPI does not report
// the backlog on every driver. It is right to about a period for a caller that catches up
// now and then, and to a period and about 120 ms after an overrun on USB Audio 1.0;
// doc/platforms.md has the other limits. In an overrun it includes what was lost behind the
// frames just returned, so that these get the right date. A backlog at the first Read reads
// as 0 until the caller has caught up once.
func (s *counters) QueuedFrames() int { return int(s.queued.Load()) }
