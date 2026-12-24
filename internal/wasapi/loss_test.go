//go:build windows && (amd64 || arm64)

package wasapi

import (
	"cmp"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// modelDriver models what a driver does with a late reader. With hides it is
// usbaudio.sys: one packet has everything it holds, the oldest audio is kept, and behind
// it the newest that the USB queue holds, with the gap between them. The queue comes in two
// packets, a moment after a full buffer and after each other. The position counts only what
// was handed out. Without it is
// usbaudio2.sys: packets of one period, or of the whole buffer when some was lost, the
// newest audio is kept, and the position shows what was lost.
type modelDriver struct {
	hides   bool
	frames  int           // in a period
	every   time.Duration // a period on the clock of the device
	buffer  int64         // in periods
	queue   time.Duration // what the USB queue holds, in one packet; 120 ms in two if zero
	most    int64         // periods in a packet, 0 for no limit
	pages   int           // frames that the buffer holds on top of whole periods, which are never handed out
	again   int64         // the period that is handed out a second time in front of the next one
	shows   int64         // periods of a hidden gap that the position shows after all
	still   bool          // the position does not move
	uneven  bool          // packets have a frame more or less by turns
	late    time.Duration // by which every third packet is late
	hiccup  time.Duration // from 1 s on, nothing comes for so long, and then all of it
	outage  time.Duration // from outAt on, the device captures nothing for so long
	outAt   time.Duration // 1 s if zero
	nominal time.Duration // when set, every is longer than this period because audio is missing, and not because of the clock

	start  time.Time
	next   int64      // the first period not handed out or lost yet
	handed int64      // periods handed out
	queued int64      // periods of the USB queue still to come
	gap    int64      // periods dropped behind the last packet
	gaps   [][2]int64 // the frames handed out before each gap, and its length
	shown  int64      // periods by which the position has moved on although it hides the gaps
	ready  time.Time  // when the USB queue has moved up
}

// queueHeld is the most that usbaudio.sys was measured to hold on top of a full buffer.
const queueHeld = 120 * time.Millisecond

// running returns for how long the device has captured.
func (d *modelDriver) running() time.Duration {
	t, at := time.Since(d.start), cmp.Or(d.outAt, time.Second)
	if t > at {
		t = max(t-d.outage, at)
	}
	return t
}

// lost returns the frames missing before the end of the last packet, or before now when
// the device did not send them.
func (d *modelDriver) lost() int64 {
	n := d.next - d.handed
	if time.Since(d.start) > cmp.Or(d.outAt, time.Second)+d.outage {
		n += int64(d.outage / d.every)
	}
	if d.nominal != 0 {
		n += int64(d.running()/d.nominal - d.running()/d.every)
	}
	return n * int64(d.frames)
}

// age returns how long ago the frame was captured that was handed out after n others.
func (d *modelDriver) age(n int64) time.Duration {
	at := n
	for _, g := range d.gaps {
		if g[0] <= n {
			at += g[1]
		}
	}
	captured := time.Duration(at) * d.every / time.Duration(d.frames)
	if captured > cmp.Or(d.outAt, time.Second) {
		captured += d.outage
	}
	return time.Since(d.start) - captured
}

func (d *modelDriver) getPacket() (capturePacket, hresult) {
	t := d.running()
	if t > time.Second && t < time.Second+d.hiccup {
		t = time.Second
	}
	have := int64(t/d.every) - d.next - d.gap
	if t%d.every < d.late && (d.next+d.gap+have)%3 == 0 {
		have--
	}
	moved := time.Since(d.ready) // since the USB queue has moved up
	if have <= 0 || moved < 0 {
		return capturePacket{}, hrBufferEmpty
	}
	n, pos := int64(1), d.handed
	if d.hides {
		queue := int64(cmp.Or(d.queue, queueHeld) / d.every)
		n = min(have, d.buffer)
		half := d.queue == 0 && d.queued == queue && moved <= d.every
		if half {
			n = min(have, queue/2)
		}
		if d.most > 0 {
			n = min(n, d.most)
		}
		if d.gap > 0 {
			d.missing(d.handed, d.gap)
			d.shown += min(d.shows, d.gap)
			d.gap = 0
		}
		pos += d.shown
		d.queued -= min(n, d.queued)
		d.ready = time.Time{}
		switch {
		case half:
			d.ready = time.Now().Add(2 * time.Millisecond)
		case n == d.buffer:
			d.queued, d.gap = queue, max(have-n-queue, 0)
			d.ready = time.Now().Add(5 * time.Millisecond)
		}
	} else {
		if over := have - d.buffer; over > 0 {
			d.missing(d.handed, over)
			n = d.buffer
		}
		pos = d.next
	}
	d.next += n
	d.handed += n
	if d.again > 0 && pos == d.again {
		pos, n = pos-1, n+1
	}
	from, to := pos*int64(d.frames), (pos+n)*int64(d.frames)
	switch {
	case d.still:
		from, to = 0, n*int64(d.frames)
	case d.uneven:
		from, to = from+pos%2, to+(pos+n)%2
	}
	return capturePacket{frames: uint32(to - from), devPos: uint64(from)}, sOK
}

// missing notes a gap of n periods after so many handed out.
func (d *modelDriver) missing(handed, n int64) {
	d.gaps = append(d.gaps, [2]int64{handed * int64(d.frames), n * int64(d.frames)})
	d.next += n
}

// client starts the device and returns a Client that captures from it. Call it inside
// the synctest bubble.
func (d *modelDriver) client(rate int) *Client {
	d.start = time.Now()
	c := silentClient(hrBufferEmpty, deviceStateActive, nil)
	c.getPacketFn = d.getPacket
	c.granted(Negotiated{Rate: rate, Channels: 1, Bits: 16}, hnsIn(d.frames, rate), uint32(d.frames*int(d.buffer)+d.pages))
	return c
}

// The devices of the tests, with 500 ms and 2 s of buffer.
var (
	uac1 = modelDriver{hides: true, frames: 480, every: 10 * time.Millisecond, buffer: 50}
	uac2 = modelDriver{frames: 480, every: 10 * time.Millisecond, buffer: 200}
)

// lossTest is a case of TestReadCountsLoss.
type lossTest struct {
	name    string
	rate    int
	dev     modelDriver
	buf     int             // frames per Read
	reads   int             // how many
	first   time.Duration   // held up in the first GetBuffer
	away    []time.Duration // before the Reads, in turn
	pauses  []time.Duration // before some of them
	apart   int             // Reads between two pauses, 702 if zero
	inCall  time.Duration   // held up before the driver answers, in every 5000th GetBuffer
	calls   int             // of GetBuffer so far
	inEmpty time.Duration   // held up after every BUFFER_EMPTY
	inQueue time.Duration   // held up after a BUFFER_EMPTY between the two packets of the USB queue
	inTaken []time.Duration // held up after every GetBuffer that returns a packet, but the first, in turn
	loaded  bool            // held up anywhere, but never for too long
	packets int             // handed out so far
	xruns   int64           // in how many Reads, or many
	missing int64           // the most frames that need not be counted at the end

	rng *rand.Rand
}

const many = -1

func (tt *lossTest) holdUp() {
	if !tt.loaded {
		return
	}
	most := tt.dev.every / 8
	if tt.rng.IntN(200) == 0 {
		most = tt.dev.every * time.Duration(tt.dev.buffer) / 6
	}
	time.Sleep(time.Duration(tt.rng.Int64N(int64(most))))
}

func (tt *lossTest) getPacket() (capturePacket, hresult) {
	time.Sleep(tt.first)
	tt.first = 0
	tt.calls++
	if tt.calls%5000 == 0 {
		time.Sleep(tt.inCall)
	}
	tt.holdUp()
	if tt.loaded && tt.rng.IntN(20) == 0 {
		return capturePacket{}, hrBufferError // it can come although there is audio
	}
	p, hr := tt.dev.getPacket()
	switch {
	case hr == hrBufferEmpty:
		time.Sleep(tt.inEmpty)
		if time.Duration(tt.dev.queued)*tt.dev.every == queueHeld/2 {
			time.Sleep(tt.inQueue)
		}
	case tt.packets > 0 && len(tt.inTaken) > 0:
		time.Sleep(tt.inTaken[tt.packets%len(tt.inTaken)])
		fallthrough
	default:
		tt.packets++
	}
	tt.holdUp()
	return p, hr
}

// beforeRead spends the time between two Reads.
func (tt *lossTest) beforeRead(i int) {
	if i > 0 && len(tt.away) > 0 {
		time.Sleep(tt.away[i%len(tt.away)])
	}
	if apart := cmp.Or(tt.apart, 702); i%apart == apart-1 && i/apart < len(tt.pauses) {
		time.Sleep(tt.pauses[i/apart])
	}
	tt.holdUp()
}

// run captures. No Read may have counted more than was lost before the last frame it
// returned, but for up to a period per gap that the position does not show, and at the end
// all of it has to be counted. When the number of overruns is known, each has to be
// counted within 8 packets.
func (tt *lossTest) run(t *testing.T) {
	d := &tt.dev
	tt.rng = rand.New(rand.NewPCG(1, 2))
	c := d.client(cmp.Or(tt.rate, 48000))
	c.getPacketFn = tt.getPacket
	buf := make([]byte, 2*cmp.Or(tt.buf, d.frames))
	var counted, xruns, lostSoFar int64
	var lostAt int // the packet with which it grew
	for i := range cmp.Or(tt.reads, 3001) {
		tt.beforeRead(i)
		_, lost, err := c.Read(buf)
		if err != nil {
			t.Fatalf("Read %d: %v", i, err)
		}
		if lost > 0 {
			counted += lost
			xruns++
		}
		most := d.lost()
		if d.hides || d.outage > 0 {
			most += xruns * int64(d.frames)
		}
		if counted > most || xruns > 0 && tt.xruns == 0 {
			t.Fatalf("Read %d: counted %d frames of %d lost", i, counted, d.lost())
		}
		if l := d.lost(); l > lostSoFar {
			lostSoFar, lostAt = l, tt.packets
		}
		if tt.xruns > 0 && tt.packets > lostAt+8 && lostSoFar-counted > int64(d.frames)+int64(c.neg.Rate)*30/1000 {
			t.Fatalf("Read %d: %d of %d lost frames are not counted after %d packets", i, lostSoFar-counted, lostSoFar, tt.packets-lostAt)
		}
	}
	if d.lost()-counted > tt.missing || tt.xruns != many && xruns != tt.xruns {
		t.Errorf("counted %d frames of %d lost in %d Reads, want %d", counted, d.lost(), xruns, tt.xruns)
	}
}

// TestReadCountsLoss runs whole captures against modelDriver.
func TestReadCountsLoss(t *testing.T) {
	const ms, s = time.Millisecond, time.Second
	with := func(d *modelDriver, change func(d *modelDriver)) modelDriver {
		changed := *d
		change(&changed)
		return changed
	}
	each := func(d ...time.Duration) []time.Duration { return d }
	times := func(n int, d time.Duration) []time.Duration { return slices.Repeat(each(d), n) }
	four := func(d time.Duration) []time.Duration { return times(4, d) }
	slow := func(d *modelDriver) { d.every += d.every / 200 }
	long := with(&uac1, func(d *modelDriver) { d.frames, d.every = 1920, 40*ms })
	tests := []lossTest{
		{name: "hidden", dev: uac1, pauses: four(700 * ms), xruns: 4},
		{name: "hidden, little more than a period and 30 ms", dev: uac1, pauses: four(670 * ms), xruns: 4, missing: 480},
		{name: "hidden, two long periods", dev: long, pauses: four(2200 * ms), xruns: 4, missing: 480},
		{name: "packets come 35 ms later from then on", dev: with(&uac1, func(d *modelDriver) { d.outage = 35 * ms }), missing: 1920},
		{name: "position that does not move", dev: with(&uac1, func(d *modelDriver) { d.still = true }), pauses: four(700 * ms), xruns: 4},
		{name: "hidden, far longer than the buffer", dev: long, pauses: four(9 * s), xruns: 4},
		{name: "hidden, 8 hours at a high rate, small reads", rate: 384000, dev: with(&uac1, func(d *modelDriver) { d.frames = 3840 }),
			buf: 1000, pauses: four(8 * time.Hour), reads: 10_000, xruns: 4},
		{name: "shown by the position", dev: uac2, pauses: four(9 * s), xruns: 4},
		{name: "hidden, held up in GetBuffer", dev: long, inCall: 3 * s, reads: 6000, xruns: many},
		{name: "hidden, on a ticker of 2.5 periods", dev: long, buf: 24000, away: each(98 * ms), pauses: four(9 * s), xruns: 4, missing: 1920},
		{name: "hidden, short USB queue, on a ticker of 10 periods", dev: with(&long, func(d *modelDriver) { d.queue = 40 * ms }), buf: 96000,
			away: slices.Concat(times(100, 400*ms), each(9*s, 200*ms)), reads: 420, xruns: 4},
		{name: "hidden, on a ticker, a quarter of an hour apart", dev: long, buf: 96000, away: each(40 * ms), pauses: four(9 * s), apart: 22_000, reads: 100_000, xruns: 4},
		{name: "hidden but for a period, two in a row after a quarter of an hour", dev: with(&long, func(d *modelDriver) { d.shows = 1 }), buf: 96000,
			away: slices.Concat(times(22_000, 40*ms), each(3*s, 3*s), times(3000, 40*ms)), reads: 25_000, xruns: many, missing: 1920},
		{name: "device sends nothing for 100 ms", dev: with(&uac2, func(d *modelDriver) { d.outage = 100 * ms }), xruns: 1},
		{name: "device sends nothing for less than a tick", dev: with(&long, func(d *modelDriver) { d.outage = 160 * ms }), buf: 96000, away: each(200 * ms), xruns: 1},
		{name: "hidden, never catches up, a quarter of an hour apart", dev: long, away: each(40 * ms), pauses: four(9 * s), apart: 22_000, reads: 100_000, xruns: 4, missing: 1920},
		{name: "hidden, always a buffer behind, slow device clock", dev: with(&long, slow), away: each(40_400 * time.Microsecond), pauses: four(2 * s), reads: 12_000, xruns: many, missing: 48000 * 4},
		{name: "hidden, work after every Read", dev: long, buf: 24000, away: each(50 * ms), pauses: four(9 * s), xruns: many, missing: 1920},
		{name: "always too slow, hidden", dev: uac1, buf: 24000, away: each(1500 * ms), xruns: many, missing: 480},
		{name: "5 percent too slow, hidden", dev: long, away: each(42 * ms), reads: 10_000, xruns: many, missing: 48000 * 44 / 10},
		{name: "too slow at every second Read, hidden", dev: uac1, buf: 24000, first: 300 * ms, away: each(0, 1500*ms), xruns: many, missing: 48_000},
		{name: "too slow at three of four Reads, hidden", dev: uac1, buf: 24000, away: each(3*s, 3*s, 3*s, 400*ms), xruns: many, missing: 48000 * 5 / 2},
		{name: "held up in every wait, hidden", dev: uac1, buf: 24000, inEmpty: 870 * ms, xruns: many, missing: 18_240},
		{name: "held up in the USB queue, hidden", dev: uac1, buf: 24000, pauses: each(700 * ms), inQueue: 870 * ms, xruns: many, missing: 24_000},
		{name: "drops 3 percent all the time", dev: with(&uac1, func(d *modelDriver) { d.every, d.nominal = 10_300*time.Microsecond, d.every }), xruns: many, missing: 20_000},
		{name: "shown by the position, then backlogs", dev: uac2, pauses: each(9*s, s, s, s), xruns: 1},
		{name: "always too slow, shown, and the device sends nothing for 3 s", dev: with(&uac2, func(d *modelDriver) { d.outAt, d.outage = time.Minute, 3*s }),
			buf: 96000, away: each(2500 * ms), reads: 60, xruns: many, missing: 6_240},
		{name: "too slow for a quarter of an hour, shown, slow device clock", dev: with(&uac2, slow), away: slices.Concat(times(400, 2500*ms), times(1000, 0)), xruns: many},
		{name: "shown by the position, then backlogs, whole periods only", dev: with(&uac2, func(d *modelDriver) { d.pages = 256 }), pauses: each(9*s, s, s, s), xruns: 1},
		{name: "a period handed out again, then a backlog", dev: with(&uac2, func(d *modelDriver) { d.again = 100 }), away: each(10 * ms), pauses: each(s)},
		{name: "backlog melts, slow device clock", dev: with(&uac2, slow), away: each(10 * ms), pauses: each(s), reads: 40_000},
		{name: "backlog in uneven packets", dev: with(&uac2, func(d *modelDriver) { d.uneven = true }), pauses: four(s)},
		{name: "audio late by 150 ms, one packet per tick", dev: with(&uac2, func(d *modelDriver) { d.hiccup = 150 * ms }), away: each(10 * ms)},
		{name: "audio late by 300 ms, then a backlog", dev: with(&uac2, func(d *modelDriver) { d.hiccup = 300 * ms }), away: slices.Concat(times(1000, 0), each(s), times(1000, 10*ms))},
		{name: "always behind, slow device clock", dev: with(&long, func(d *modelDriver) { d.hides, d.buffer = false, 5; slow(d) }), first: 100 * ms, away: each(40_200 * time.Microsecond)},
		{name: "held up after every packet", dev: uac1, buf: 24000, inTaken: each(490*ms, 300*ms)},
		{name: "backlog in packets of at most 4 periods", dev: with(&uac1, func(d *modelDriver) { d.most = 4 }), pauses: four(400 * ms)},
		{name: "device clock 0.9 percent slow", dev: with(&uac1, func(d *modelDriver) { d.every = 10_090 * time.Microsecond }), reads: 10_000},
		{name: "device clock 0.9 percent slow, tiny packets", rate: 8000, dev: modelDriver{hides: true, frames: 24, every: 3027 * time.Microsecond, buffer: 60}},
		{name: "late at the end of every check", dev: modelDriver{frames: 960, every: 20 * ms, buffer: 100}, away: each(75*ms, 0, 0, 0)},
		{name: "late in the period", dev: long, pauses: four(78 * ms), inEmpty: 5 * ms},
		{name: "first Read late", dev: uac1, first: 3 * s, missing: 3 * 48000},
		{name: "first Read late, shown", dev: uac2, first: 1500 * ms},
		{name: "first Read late, shown, then a backlog", dev: uac2, first: 1500 * ms, away: slices.Concat(times(153, 0), each(s), times(2000, 10*ms))},
		{name: "first Read late, shown, then held up twice", dev: with(&long, func(d *modelDriver) { d.hides = false }), first: 317 * ms,
			away: slices.Concat(times(5, 0), each(577*ms), times(10, 0), each(317*ms), times(500, 0))},
		{name: "on a ticker of 2.9 periods", dev: uac1, buf: 24000, away: each(28_575 * time.Microsecond)},
		{name: "loaded host", dev: with(&uac2, func(d *modelDriver) { d.late = 9 * ms }), loaded: true},
		{name: "loaded host, long periods", dev: with(&long, func(d *modelDriver) { d.late = 15 * ms }), loaded: true},
	}
	for i := range tests {
		t.Run(tests[i].name, func(t *testing.T) { synctest.Test(t, tests[i].run) })
	}
}

// dropOutTest is a case of TestReadCountsADropOut.
type dropOutTest struct {
	dev   modelDriver
	tick  time.Duration
	burst int // Reads at once, after so many ticks
}

// run captures until 3 s after the device goes on.
func (tt *dropOutTest) run(t *testing.T) {
	const waits = 250 * time.Millisecond // the longest between two GetBuffer
	d := &tt.dev
	c := d.client(48000)
	buf := make([]byte, 2*d.frames)
	var counted, xruns int64
	var first time.Duration // after the device went on
	for i := 0; time.Since(d.start) < d.outage+4*time.Second; i++ {
		if i%tt.burst == 0 {
			time.Sleep(tt.tick * time.Duration(tt.burst))
		}
		_, lost, err := c.Read(buf)
		if err != nil {
			t.Fatal(err)
		}
		if lost > 0 {
			counted += lost
			xruns++
			if xruns == 1 {
				first = time.Since(d.start) - time.Second - d.outage
			}
		}
	}
	want, short, most := framesDuring(d.outage, 48000), int64(480), int64(1)
	if tt.tick > 0 {
		short, most = short+framesDuring(waits, 48000), 2
	}
	if xruns < 1 || xruns > most || counted > want+480 || counted < want-short || first > waits+8*d.every {
		t.Errorf("counted %d of %d frames in %d Reads, from %v later on", counted, want, xruns, first)
	}
}

// TestReadCountsADropOut has a device that sends nothing for a while. One caller reads as
// fast as it can. The others take one packet per tick, or four after four ticks, so that
// they never read, or not soon, what came while Read was waiting for the device: for them
// most of the loss has to be counted at once and the rest may follow. The length of the
// buffer must not matter.
func TestReadCountsADropOut(t *testing.T) {
	for i := range 4 * 4 * 12 {
		tt := dropOutTest{dev: uac2, burst: 1}
		switch i % 4 {
		case 1:
			tt.tick = uac2.every * 99 / 100
		case 2:
			tt.tick = uac2.every
		case 3:
			tt.tick, tt.burst = uac2.every, 4
		}
		tt.dev.buffer = []int64{25, 50, 100, 200}[i/4%4]
		tt.dev.outage = 300*time.Millisecond + time.Duration(i/16)*310*time.Millisecond
		t.Run(fmt.Sprintf("%d Reads per %v, buffer %d, nothing for %v", tt.burst, tt.tick*time.Duration(tt.burst), tt.dev.buffer, tt.dev.outage),
			func(t *testing.T) { synctest.Test(t, tt.run) })
	}
}

// TestReadCountsLossSoon has the overrun at every place in a check. It has to be counted
// once, with the fourth packet after that of the whole buffer, also for a caller that takes
// one packet per tick and never has to wait for it.
func TestReadCountsLossSoon(t *testing.T) {
	buf := make([]byte, 2*24000)
	for i := range 20 {
		before, away := 20+i/2, uac1.every*time.Duration(i%2)
		synctest.Test(t, func(t *testing.T) {
			d := uac1
			c := d.client(48000)
			var counts []int // after how many Reads
			for i := range before + 20 {
				time.Sleep(away)
				if i == before {
					time.Sleep(900 * time.Millisecond)
				}
				_, lost, err := c.Read(buf)
				if err != nil {
					t.Fatal(err)
				}
				if lost > 0 {
					counts = append(counts, i-before)
				}
			}
			if len(counts) != 1 || counts[0] != 4 {
				t.Errorf("overrun after %d packets, %v between two Reads: counted after %v more, want once after 4", before, away, counts)
			}
		})
	}
}

// TestReadCountsAGapOnce has a driver that says BUFFER_EMPTY for 1.5 s and then shows in its
// position that 1 s is missing. The rest of it is there, and the caller, which takes one
// packet per tick, never catches up with it.
func TestReadCountsAGapOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := silentClient(hrBufferEmpty, deviceStateActive, nil)
		c.granted(Negotiated{Rate: 48000, Channels: 1, Bits: 16}, 100_000, 96000)
		start, next := time.Now(), 0 // period
		c.getPacketFn = func() (capturePacket, hresult) {
			due := int(time.Since(start) / (10 * time.Millisecond))
			if next == 99 && due >= 250 {
				next = 199
			}
			if next >= due || next == 99 {
				return capturePacket{}, hrBufferEmpty
			}
			next++
			return capturePacket{frames: 480, devPos: uint64(480 * (next - 1))}, sOK
		}
		var counted int64
		for range 1000 {
			time.Sleep(10 * time.Millisecond)
			_, lost, err := c.Read(make([]byte, 2*480))
			if err != nil {
				t.Fatal(err)
			}
			counted += lost
		}
		if counted != 48000 {
			t.Errorf("counted %d frames, want the 48000 that the position shows", counted)
		}
	})
}

// TestReadCountsASleep has the system sleep for 3 s, the device and the caller at once.
func TestReadCountsASleep(t *testing.T) {
	for _, d := range []modelDriver{uac1, uac2} {
		synctest.Test(t, func(t *testing.T) {
			d.outage = 3 * time.Second // from 1 s on
			c := d.client(48000)
			var counted int64
			read := func() {
				_, lost, err := c.Read(make([]byte, 2*24000))
				if err != nil {
					t.Fatal(err)
				}
				counted += lost
			}
			for time.Since(d.start) < time.Second {
				read()
			}
			time.Sleep(time.Until(d.start.Add(time.Second + d.outage)))
			for range 100 {
				read()
			}
			if counted < 3*48000-480 || counted > 3*48000+480 {
				t.Errorf("hides %v: counted %d frames, want 3 s", d.hides, counted)
			}
		})
	}
}

// queuedTest is a case of TestReadQueued.
type queuedTest struct {
	name  string
	dev   modelDriver
	buf   int           // frames per Read
	away  time.Duration // between two Reads
	pause time.Duration // once between two Reads,
	held  time.Duration // and in GetBuffer, once before the driver answers and once after
}

// run captures and compares Queued with the age of the last frame after every Read. Until a
// gap is counted, for at most 8 packets, it can be too high by up to 150 ms more.
func (tt *queuedTest) run(t *testing.T) {
	d := &tt.dev
	c := d.client(48000)
	var before, held time.Duration
	var packets, lostAt int // handed out so far, and up to the last gap
	c.getPacketFn = func() (capturePacket, hresult) {
		time.Sleep(before)
		before = 0
		p, hr := d.getPacket()
		if hr == sOK {
			time.Sleep(held)
			held = 0
			packets++
		}
		return p, hr
	}
	buf, period := make([]byte, 2*tt.buf), int64(d.frames)
	var delivered, counted, most, lostSoFar int64
	if d.outage == 0 { // the caller in that case never catches up
		time.Sleep(400 * time.Millisecond) // what waits at the first Read is not known until it is read
	}
	for i := range 2000 {
		time.Sleep(tt.away)
		switch i {
		case 500:
			time.Sleep(tt.pause)
		case 1000:
			before = tt.held
		case 1500:
			held = tt.held
		}
		n, lost, err := c.Read(buf)
		if err != nil || c.Queued() < 0 {
			t.Fatalf("Read %d: %d frames queued, %v", i, c.Queued(), err)
		}
		delivered += int64(n)
		counted += lost
		if i < 200 && d.outage == 0 {
			continue
		}
		most = max(most, c.Queued())
		tooHigh := period
		if d.lost() > lostSoFar {
			lostSoFar, lostAt = d.lost(), packets
		}
		if packets < lostAt+8 {
			tooHigh += min(max(lostSoFar-counted, 0), 7200)
		}
		if off := c.Queued() - framesDuring(d.age(delivered-1), 48000); off < -period || off > tooHigh {
			t.Fatalf("Read %d: %d frames queued, %d too many", i, c.Queued(), off)
		}
	}
	least := framesDuring(tt.pause, 48000) - int64(d.frames+tt.buf)
	if !d.hides { // the position shows the loss at once
		least = min(least, int64(c.neg.BufferFrames)-period)
	}
	if most < least {
		t.Errorf("at most %d frames queued after %v away, want at least %d", most, tt.pause, least)
	}
}

// TestReadQueued checks that Queued tells when the frames of a Read were captured, within a
// period, also in an overrun that is not counted yet.
func TestReadQueued(t *testing.T) {
	const ms, s = time.Millisecond, time.Second
	for _, tt := range []queuedTest{
		{"backlog in one packet, small reads", uac1, 200, 0, 300 * ms, 0},
		{"more than the buffer, small reads", uac1, 200, 0, 600 * ms, 0},
		{"overrun shown by the position", uac2, 480, 0, 9 * s, 400 * ms},
		{"overrun shown by the position, small reads", uac2, 200, 0, 9 * s, 0},
		{"hidden overrun", uac1, 24000, 0, 9 * s, 400 * ms},
		{"hidden overrun, work after every Read", uac1, 480, 5 * ms, 9 * s, 0},
		{"hidden overrun, short USB queue, work after every Read", modelDriver{hides: true, frames: 480, every: 10 * ms, buffer: 50, queue: 40 * ms}, 480, 5 * ms, 9 * s, 0},
		{"hidden overrun, short USB queue", modelDriver{hides: true, frames: 1920, every: 40 * ms, buffer: 50, queue: 40 * ms}, 96000, 0, 9 * s, 400 * ms},
		{"hidden overrun, work after small reads", uac1, 256, 3733 * time.Microsecond, 9 * s, 0},
		{"hidden overrun, catches up slowly", uac1, 200, 3333 * time.Microsecond, 9 * s, 0},
		{"hidden overrun, on a ticker", uac1, 24000, 24 * ms, 9 * s, 0},
		{"hidden overruns, always too slow", uac1, 24000, 1500 * ms, 9 * s, 0},
		{"backlog after a loss too short to count, on a ticker", modelDriver{frames: 480, every: 10 * ms, buffer: 200, outage: 5 * ms}, 480, 10 * ms, s, 0},
		{"gap shorter than a tick", modelDriver{hides: true, frames: 1920, every: 40 * ms, buffer: 50, outage: 160 * ms}, 96000, 200 * ms, 0, 0},
		{"gap of 100 ms", modelDriver{frames: 480, every: 10 * ms, buffer: 200, outage: 100 * ms}, 480, 0, 0, 0},
		{"slow device clock", modelDriver{frames: 480, every: 10*ms + 50*time.Microsecond, buffer: 200}, 480, 0, 300 * ms, 0},
	} {
		t.Run(tt.name, func(t *testing.T) { synctest.Test(t, tt.run) })
	}
}
