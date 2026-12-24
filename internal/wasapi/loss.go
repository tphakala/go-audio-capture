//go:build windows && (amd64 || arm64)

package wasapi

import "time"

// Parameters of lossClock.
const (
	lossPackets = 4                      // how many packets a check covers; the documents promise a count within twice that many
	lossSlack   = 30 * time.Millisecond  // how late a packet can come (15 ms seen), and how coarse time.Now can be
	usbQueue    = 120 * time.Millisecond // the most usbaudio.sys holds on top of a full buffer, and what may still come after a BUFFER_EMPTY
	clockDrift  = 100                    // divisor: 1 percent, more than two clocks drift apart
)

// lossClock finds the audio a driver lost without a jump of its position, and
// estimates what a Read left queued. usbaudio.sys (USB Audio 1.0) counts only the
// frames it hands out, so when it drops some, nothing but the clock shows it.
//
// The lag is the audio due since the first packet minus frames, taken when a packet has
// come. A backlog raises it for a while, a loss for good. The two are told apart by a sign
// that nothing was left behind a packet, because then the lag was at most a period and the
// lateness of a packet, and the rest is lost. One sign is a BUFFER_EMPTY after the packet.
// The other one is a packet shorter than an earlier one, on usbaudio.sys, which hands out
// everything it has as one packet; other drivers hand out one period or the whole buffer.
// Neither says anything about a packet of the whole buffer and a short one behind it:
// usbaudio.sys still has audio in its USB queue then, and hands it out in up to two
// packets, a moment after each other. A pause of the process at any point cannot look like
// a loss, because the next packet comes meanwhile, and no BUFFER_EMPTY.
//
// Every lossPackets packets the lowest lag since the last check is taken, so that a late
// packet does not make a count longer. A packet of the whole buffer ends a check, too: what
// the driver dropped lies behind it, so the packets up to it say nothing about that, and
// those after it count it once.
//
// A caller that always finds one more packet waiting gets no sign. For that one, sure has
// what must be lost: what was due at the last BUFFER_EMPTY, when that is too much to be only
// late, or beyond what the driver can hold, up to usbQueue too little. In between, the two
// clocks can drift apart, and what they may have drifted is not taken for a loss.
type lossClock struct {
	start   time.Time // when the first packet came
	frames  int64     // due by the clock when nothing is queued: taken from packets, lost, and the drift of the clock
	checked int64     // frames up to which the allowance for that drift is used
	last    int64     // the lag at the last check
	low     int64     // the lowest lag since then, last included
	sure    int64     // frames that must be lost, up to a tolerance, and are not counted yet
	dry     int64     // the lag at a BUFFER_EMPTY since the last packet, when it is too long to be only late
	packets int       // how many came since the last check
	left    int64     // how many more frames the buffer could hold after the last packet
	full    bool      // whether that was the whole buffer, or came from the USB queue behind one, so that more may follow
	longest int64     // the most frames in a packet so far, those of the whole buffer aside
	empty   bool      // whether nothing was left behind a packet since the last check
}

// noteEmpty takes a BUFFER_EMPTY from a GetBuffer called at asked.
func (l *lossClock) noteEmpty(asked time.Time, neg Negotiated) {
	if l.start.IsZero() || l.full {
		return
	}
	l.empty = true
	if lag := l.lag(asked, neg.Rate); lag > tolerance(neg)+framesDuring(usbQueue, neg.Rate) {
		l.dry = lag
	}
}

// notePacket takes a packet of n frames from a GetBuffer called at asked that returned
// at came. moved is how far it moves the stream on: its new frames and those lost
// before them by its position. It returns how many more were lost before it.
func (l *lossClock) notePacket(asked, came time.Time, n, moved int64, neg Negotiated) (lost int64) {
	period := int64(neg.PeriodFrames)
	wasFull := l.left == 0
	l.left = int64(neg.BufferFrames) - n
	if l.left < period { // a driver may hand out whole periods only
		l.left = 0
	} else {
		l.longest = max(l.longest, min(n, moved))
	}
	l.full = l.left == 0 || wasFull && n <= framesDuring(usbQueue, neg.Rate)
	if l.start.IsZero() {
		l.start = came
		return 0
	}
	l.checked = max(l.checked, l.frames-max(l.low, 0)*clockDrift) // so far the clocks have not drifted apart by more than the lag
	l.frames += moved
	lag := l.lag(came, neg.Rate)
	if moved <= n { // else the position shows what is missing since the last packet
		l.sure = max(l.sure, l.dry)
	}
	l.sure = min(l.sure, lag) // what comes after all was only late
	l.dry = 0
	l.low = min(l.low, lag)
	l.packets++
	if n+period/2 < l.longest && !l.full && came.Sub(asked) < lossSlack/4 {
		l.empty, l.sure = true, lag // the driver had no more, and that just now: the process was not held up in between
	}
	if l.packets == lossPackets || l.left == 0 {
		lost = l.check(lag, neg)
		l.last = l.lag(came, neg.Rate)
		l.packets, l.empty, l.low = 0, false, l.last
	}
	// After the check, because what a full driver dropped lies behind this packet. From
	// asked and not came, or a pause between the two would count.
	l.sure = max(l.sure, l.lag(asked, neg.Rate)-l.left-framesDuring(usbQueue, neg.Rate))
	return lost
}

// check returns the frames that were lost before the packet with the lowest lag, and moves
// l.frames on by them, or else by what the clocks may have drifted. lag is that of the last
// packet.
func (l *lossClock) check(lag int64, neg Negotiated) (lost int64) {
	level := l.low
	switch {
	case l.empty:
	case l.left > 0 && l.last-lag > int64(neg.PeriodFrames): // the caller is catching up, so a sign will come
		level = 0
	default:
		level = min(level, l.sure)
	}
	allowance := l.frames - l.checked // in frames of audio
	moved := min(level, allowance/clockDrift)
	if level > tolerance(neg)+allowance/clockDrift {
		lost, moved, allowance = level, level, 0
	} else {
		allowance -= moved * clockDrift
	}
	l.frames += moved
	l.checked = l.frames - allowance
	l.sure = max(l.sure-moved, 0)
	return lost
}

// queued estimates how many frames were captured since the last packet. Lost ones are among
// them only behind a packet of the whole buffer, else they lie before the packet.
func (l *lossClock) queued(now time.Time, neg Negotiated) int64 {
	n := l.lag(now, neg.Rate)
	if l.left > 0 {
		n -= l.sure
	}
	return max(n, 0)
}

// tolerance is the longest lag of a packet that left nothing behind when nothing is lost.
func tolerance(neg Negotiated) int64 {
	return int64(neg.PeriodFrames) + framesDuring(lossSlack, neg.Rate)
}

// lag returns the frames due since the first packet beyond l.frames.
func (l *lossClock) lag(now time.Time, rate int) int64 {
	return framesDuring(now.Sub(l.start), rate) - l.frames
}

// framesDuring returns the frames at rate in d. Whole seconds and the remainder are
// scaled apart: d * rate overflows int64 after a few hours at 384 kHz.
func framesDuring(d time.Duration, rate int) int64 {
	return int64(d/time.Second)*int64(rate) + int64(d%time.Second)*int64(rate)/int64(time.Second)
}
