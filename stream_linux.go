//go:build linux

package capture

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tphakala/go-audio-capture/internal/alsa"
)

// pcm is the ALSA device seam that Stream drives; *alsa.PCM satisfies it, and
// tests inject a fake. openPCM is a package var so tests can substitute a
// hardware-free implementation.
type pcm interface {
	Negotiate(rate, channels int, format uint32, periodFrames, periods, minBufferFrames int) (alsa.Negotiated, error)
	Start() error
	ReadI(buf []byte, frames int) (int, error)
	Recover(err error) error
	Status() (alsa.Status, error)
	Probe() error
	Close() error
}

// Recovery budgets for one Read call. Read returns as soon as frames arrive, so
// these count recoveries within one gap in the data and a stream with periodic
// xruns between good reads never reaches them. Real sequences inside one gap are
// 2-3 recoveries long, so 8 leaves margin. One stall restart is tried; a second
// EIO in the same gap means the restart did not help and the caller must reopen.
const (
	maxRecoveriesWithoutData = 8
	maxStallRestarts         = 1
)

var openPCM = func(card, device int) (pcm, error) {
	p, err := alsa.OpenPCM(card, device)
	if err != nil {
		return nil, err
	}
	return p, nil
}

// monoNow returns CLOCK_MONOTONIC in nanoseconds: the clock that setSwParams in
// internal/alsa selects for trigger_tstamp, so the two compare directly, and one
// that wall-clock steps (NTP, a manual change) do not move.
func monoNow() int64 { return clockNow(unix.CLOCK_MONOTONIC) }

// rawNow returns CLOCK_MONOTONIC_RAW in nanoseconds: the queue estimate's clock.
// NTP does not slew it (CLOCK_MONOTONIC can be slewed by up to 83333 ppm under
// chrony), so the drift the estimate allows for is crystal against crystal.
func rawNow() int64 { return clockNow(unix.CLOCK_MONOTONIC_RAW) }

// sleepTime returns how long the system has been suspended since boot, in
// nanoseconds: CLOCK_MONOTONIC stops during a suspend and CLOCK_BOOTTIME does not.
// A pause of the process between the two reads only makes the difference larger, so
// the smallest of a few is the one without a pause.
func sleepTime() int64 {
	slept := int64(math.MaxInt64)
	for range 3 {
		mono := clockNow(unix.CLOCK_MONOTONIC)
		slept = min(slept, clockNow(unix.CLOCK_BOOTTIME)-mono)
	}
	return slept
}

// clockNow reads a kernel clock in nanoseconds. It is a system call and does not
// allocate. It cannot fail here: every clock it is asked for exists on every
// supported kernel. It is a package var so tests drive the shortfall window, the
// loss estimate and the queue estimate with a fake clock instead of sleeping.
var clockNow = func(id int32) int64 {
	var ts unix.Timespec
	_ = unix.ClockGettime(id, &ts)
	return ts.Nano()
}

// Shortfall check parameters. The hardware pointer of some drivers advances
// slower than real time for a small period geometry, so ReadI keeps succeeding on
// a pointer that is already short and no errno ever reports it. Read therefore
// compares the frames the device captured with the time it ran. The window does not
// depend on the buffer, because the frames that sit unread are counted
// (checkShortfall). It is judged every half window, and at least 20 periods long, so
// that the period of slack the pointer needs stays at half the 10% tolerance.
const (
	minShortfallWindow     = 2 * int64(time.Second)
	shortfallWindowPeriods = 20
	shortfallTolPercent    = 10
)

// Stream is an open capture stream. Read is single-consumer; Close may be
// called from another goroutine to unblock a parked Read.
type Stream struct {
	pcm        pcm
	cfg        Config
	frameBytes int
	xruns      atomic.Uint64
	lost       atomic.Uint64
	queued     atomic.Int64
	closed     atomic.Bool

	// Shortfall check, touched only by Read (single-consumer). See checkShortfall.
	window int64    // the run time judged at once in ns: max(2 s, 20 periods)
	run    position // where the open run began, less the frames returned since; at is 0 when none is open
	ran    span     // the runs of this half window that ended at a known stop
	before span     // the half window before this one
	short  shortage // where the open run was found more than a period short; at is 0 when it was not

	// Loss accounting, set by Start before the first Read and touched only by Read
	// after that. See countLost.
	last  position // the last position known, less the frames returned since: from Start, after a recovery, or at the end of a half window; at is 0 before Start
	slept int64    // sleepTime already accounted for

	// Queue estimate, touched only by Read. See noteQueue.
	qAt int64 // CLOCK_MONOTONIC_RAW of the last estimate; 0 before the first successful ReadI
	qNs int64 // the estimated queue then, in ns of audio at the nominal rate
}

// shortfallWindow returns the shortfall window length in nanoseconds for a
// stream that negotiated rate and periodFrames.
func shortfallWindow(rate, periodFrames int) int64 {
	return max(minShortfallWindow, shortfallWindowPeriods*nsIn(int64(periodFrames), rate))
}

// Open configures and opens a capture stream. It negotiates the exact requested
// rate (failing with *BadRateError otherwise), applies the defaults (a 20 ms period
// and a 2 s buffer), and returns a stream that is prepared but not yet started; call
// Start before Read. The period size and count are buffering parameters: they
// are raised to the floor in applyGeometryFloor, the device may then move them
// to the nearest values it accepts, and Negotiated reports the result.
// BufferFrames, when set, raises the count further until the buffer holds that
// many frames at the period size the device granted, or is as large as the
// device allows. A buffer the device cannot commit is halved, down to Periods (4
// when that is 0), before Open fails. A negative PeriodFrames, Periods or
// BufferFrames, or any
// numeric field above 2147483647, fails with *ConfigError. On failure Open
// returns a typed error: *BadDeviceError for a malformed device id,
// *DeviceNotFoundError (which unwraps to ErrDeviceGone) when a well-formed
// stable id matches no present device, *AmbiguousDeviceError when it matches
// more than one, *BadRateError for an unsupported rate, *BadFormatError for an
// unsupported channel/format combination, *GeometryError when the device refuses
// every period geometry near the requested one or the buffer cannot be
// allocated, ErrDeviceInUse when another application holds the device (Open
// fails at once rather than waiting for it to be released), and ErrDeviceGone
// when the device is missing or was removed (see ErrDeviceGone for a removal
// still in progress). A busy card that is no longer the
// unit a stable id resolved to reports ErrDeviceGone, not ErrDeviceInUse. A
// caller that already holds a DeviceInfo can use OpenDevice, which usually skips
// the id resolution.
func Open(cfg Config) (*Stream, error) {
	// Cheap, device-independent checks first, so an obviously invalid config is
	// rejected before a /proc + /sys enumeration resolves the id. SupportedRates
	// (prepareQuery) orders its checks the same way, so both entry points agree on
	// which error a caller sees when more than one field is bad.
	format, err := validateStreamConfig(cfg)
	if err != nil {
		return nil, err
	}
	r, err := resolveForOpen(cfg.Device)
	if err != nil {
		return nil, err
	}
	return openResolved(r, cfg, format)
}

// OpenDevice opens a DeviceInfo that Devices or Resolve returned in this process,
// in most cases without resolving its id again. A caller that has just resolved
// a device (to show it, or to check that it is present) avoids the second /proc
// + /sys enumeration that Open performs; the exception is described below.
//
// It opens d.Card and d.Device, then re-reads the card's identity from sysfs, so
// a stable d.ID (and d.PortID, when set) must still name that card or OpenDevice
// fails with ErrDeviceGone and closes it. A DeviceInfo that has gone stale
// therefore never opens a different unit; call Resolve again and retry. A
// DeviceInfo with IDStable false names a card index, so its address is opened
// unverified, as Open does for "hw:N,D". Do not persist a DeviceInfo: its Card is
// a current-boot index. Persist the ID, or the PortID to pin one of two units
// with the same serial.
//
// A USB ID in the serial form with no PortID (the port could not be derived) is
// resolved as Open would resolve it: nothing read after the open can tell two
// units with one serial apart, so it enumerates and reports
// *AmbiguousDeviceError when more than one matches.
//
// Config.Device is ignored; d decides what opens, and Negotiated reports d.ID as
// the device. Errors are those of Open, plus *ConfigError (field "device") for an
// empty ID and *BadDeviceError when the fields disagree in a way visible before
// the open: a numeric ID naming another Card or Device, a stable ID naming
// another Device, or a PortID that does not match the ID. A stable ID cannot
// name a card index, so a wrong Card with a stable ID surfaces after the open as
// ErrDeviceGone, and in the serial-form-without-PortID case above Card is not
// used at all.
//
//nolint:gocritic // hugeParam: OpenDevice runs once per stream, and a value parameter has no nil case and takes a Resolve result or a map element directly.
func OpenDevice(d DeviceInfo, cfg Config) (*Stream, error) {
	format, err := validateStreamConfig(cfg)
	if err != nil {
		return nil, err
	}
	r, err := resolveDeviceInfo(&d)
	if err != nil {
		return nil, err
	}
	cfg.Device = d.ID
	return openResolved(r, cfg, format)
}

// validateStreamConfig runs the device-independent checks shared by Open and
// OpenDevice and returns the ALSA format for cfg.Format.
func validateStreamConfig(cfg Config) (uint32, error) {
	if cfg.Rate <= 0 {
		return 0, &ConfigError{Field: "rate", Reason: "must be positive"}
	}
	if err := checkChannels(cfg.Channels); err != nil {
		return 0, err
	}
	if err := checkMax("rate", cfg.Rate, math.MaxInt32); err != nil {
		return 0, err
	}
	if err := cfg.checkGeometry(); err != nil {
		return 0, err
	}
	return alsaFormat(cfg.Format)
}

// applyGeometryFloor raises a requested geometry to at least a 1 ms period, 2
// periods and a 20 ms buffer; it never lowers any value. The capture stop
// threshold is the buffer and the wake-up threshold (avail_min) is one period,
// so with one period snd_pcm_update_state stops the stream before it wakes the
// reader, and the stream is already in XRUN every time the reader wakes. The
// kernel accepts smaller periods and buffers but can then deliver fewer frames
// than real time without any overrun: snd-usb-audio sizes capture URBs to under
// a period, down to one 125 us microframe for sub-ms periods, and a host that
// misses microframes advances the hardware pointer by nothing;
// snd_pcm_update_hw_ptr0 sees the pointer only modulo the buffer and corrects
// at most one wrap, and its jiffies check runs only in xrun_debug mode, so a
// timer-driven driver (snd-aloop) that moves a whole buffer between updates
// loses those frames silently. The buffer floor is met by adding periods, not
// by growing the period: capture wake-up latency follows the period
// (avail_min), so more periods cost only ring memory. Inputs are already
// defaulted (all >= 1). The arithmetic never forms periodFrames * periods or
// rate + 999, so it cannot overflow a 32-bit int.
func applyGeometryFloor(rate, periodFrames, periods int) (frames, count int) {
	periodFloor := 1 + (rate-1)/1000 // ceil(rate/1000): 1 ms
	frames = max(periodFrames, periodFloor)
	bufferPeriods := 1 + (bufferFloor(rate)-1)/frames
	return frames, max(periods, bufferPeriods, minPeriods)
}

// checkChannels validates a channel count for Open and the capability queries.
func checkChannels(channels int) error {
	if channels < 1 {
		return &ConfigError{Field: "channels", Reason: "must be at least 1"}
	}
	return checkMax("channels", channels, math.MaxInt32) // the ALSA fields are 32 bits wide
}

// openResolved opens the card r names, confirms it is still the unit r was
// resolved from, and negotiates cfg on it. cfg.Device is only recorded in the
// stream's Negotiated config.
func openResolved(r resolved, cfg Config, format uint32) (*Stream, error) {
	periodFrames, periods := applyGeometryFloor(cfg.Rate,
		cmp.Or(cfg.PeriodFrames, alsa.DefaultPeriodFrames(cfg.Rate)), // ~20 ms
		cmp.Or(cfg.Periods, alsa.DefaultPeriods))

	p, err := openPCM(r.card, r.device)
	if err != nil {
		// A card that took over the index of the one we resolved can be busy or
		// absent for reasons that say nothing about our unit. Show the card is
		// still ours before attributing the failure to it, or a busy stranger reads
		// as ErrDeviceInUse and the caller retries against it forever.
		if verr := verifyCardIdentity(r); verr != nil {
			return nil, verr
		}
		// A device that is absent or removed at open time fails here (the PCM
		// node is missing, or the driver reports the card gone). Classify it the
		// same way as a mid-stream loss so a caller can retire it with
		// errors.Is(err, ErrDeviceGone), and a busy device as ErrDeviceInUse,
		// matching what SupportedRates and the Windows Open path already do.
		return nil, translateOpenError(err, cfg.Channels, cfg.Format)
	}
	// Close the resolve-to-open window: between matching the id to a card index
	// and opening it, that card could have been unplugged and another one taken
	// the index. Confirm the card we are now holding is still the one asked for
	// before any audio is read from it.
	if err := verifyCardIdentity(r); err != nil {
		_ = p.Close()
		return nil, err
	}
	// The floor above counts periods of the requested size. The minimum buffer holds
	// for the size the driver grants as well.
	n, err := p.Negotiate(cfg.Rate, cfg.Channels, format, periodFrames, periods, cfg.minBuffer())
	if err != nil {
		// Probe before closing to tell a device that vanished mid-open from any
		// other cause.
		if removalConfirmed(p, err) {
			err = ErrDeviceGone
		}
		_ = p.Close()
		return nil, translateOpenError(err, cfg.Channels, cfg.Format)
	}
	return &Stream{
		pcm: p,
		cfg: Config{
			Device:       cfg.Device,
			Rate:         n.Rate,
			Channels:     n.Channels,
			Format:       cfg.Format,
			PeriodFrames: n.PeriodFrames,
			Periods:      n.Periods,
			BufferFrames: n.BufferFrames,
		},
		frameBytes: cfg.Channels * cfg.Format.BytesPerSample(),
		window:     shortfallWindow(n.Rate, n.PeriodFrames),
	}, nil
}

// Negotiated returns the configuration the hardware accepted, with the actual
// rate, period size, period count and buffer size filled in. Opening its embedded
// Config again gives the same geometry, except that a buffer under 20 ms, or a
// single period, is raised when the device can do more. Its BufferFrames is a
// minimum like any other: set it to 0 when reopening with a smaller PeriodFrames
// or Periods. All three are counts, not durations: at another Rate set them
// again, or to 0 for the defaults.
func (s *Stream) Negotiated() Negotiated { return Negotiated{Config: s.cfg} }

// Start begins capture. Call it once before the first Read. A failure a device
// removal can produce is probed for up to 100 ms before it is returned.
func (s *Stream) Start() error {
	if s.closed.Load() {
		return ErrClosed
	}
	// Taken before START: capture may overrun or be suspended before the process
	// gets to run again.
	origin, slept := s.originAt(monoNow()), sleepTime()
	if err := s.pcm.Start(); err != nil {
		// A device unplugged between Open and Start surfaces as ErrDeviceGone when
		// START fails with ENODEV, or with an errno removalConfirmed confirms.
		return s.terminalError(err)
	}
	s.last, s.slept = origin, slept
	return nil
}

// Read fills buf with whole interleaved frames and returns the number of frames
// read. It blocks until buf is full, so a buf of one period (Negotiated reports its
// size) keeps the delay short, however long the driver's buffer is.
//
// Recoverable failures are handled internally and counted (see Xruns): an overrun is
// restarted, a system suspend is resumed, and a stalled stream (EIO, the kernel's read
// timeout) gets one restart. A process that was paused for longer than the
// buffer (SIGSTOP, the freezer) comes back to an overrun. LostFrames (Linux
// only) estimates the frames lost to each of these, and QueuedFrames (Linux
// only) estimates how much captured audio a Read leaves in the buffer. Recovery
// is bounded per call: a second stall, or more than a handful of recoveries
// without any frames being delivered, returns a *StallError (which unwraps to
// ErrDeviceStalled and to the last errno); if one PVERSION probe at that point
// finds the device gone, it returns ErrDeviceGone instead.
//
// Read also compares the frames the device captures with the time it runs: over a
// window of at least 2 s (and 20 periods) it returns a *ShortfallError, which also
// unwraps to ErrDeviceStalled, when the device captured more than 10% plus one period
// fewer frames than the rate implies (a period geometry the driver accepts can
// make its hardware pointer run slower than real time without any overrun, and
// delivery can stop for longer than that and go on with no error). The window
// starts at the first successful Read and goes on across overruns and suspends,
// without the time they took; ShortfallError has the exact limit and what the
// check cannot judge.
//
// Read returns ErrClosed when the stream is closed and ErrDeviceGone when the device
// disappears (e.g. a USB capture device unplugged mid-stream, including while
// Read is parked in the driver or while it restarts the stream); an error a
// removal can produce is first probed for up to 100 ms, so it can take that
// long to return (see ErrDeviceGone for a removal still in progress). Any other
// unrecoverable error wraps the errno and names the ioctl. Any error leaves the
// stream unusable (a short read, fewer frames than requested, is not an error
// and returns a nil error): the caller must Close it (Read does not release the
// device fd on its own) and, to resume, Open a new stream.
func (s *Stream) Read(buf []byte) (int, error) {
	if s.closed.Load() {
		return 0, ErrClosed
	}
	frames := len(buf) / s.frameBytes
	if frames == 0 {
		return 0, nil
	}
	var recoveries, stalls int
	var brk position
	var slept int64
	for {
		unstarted := s.last.at == 0
		if unstarted || recoveries > 0 {
			slept = sleepTime() // before ReadI: a suspend during it is the next gap's
		}
		entered := monoNow()
		n, err := s.pcm.ReadI(buf, frames)
		if err == nil {
			returned := rawNow()
			switch {
			case unstarted:
				// A read of more than the buffer starts a prepared stream by itself.
				s.last, s.slept = s.originAt(entered), slept
			case recoveries > 0:
				s.last = position{at: entered} // brk holds the one before
			}
			s.last.unread -= int64(n)
			if recoveries > 0 || s.qAt == 0 {
				// The first read of an epoch, which also waited for the device to start
				// capturing: STATUS gives the point where the estimates begin. In the first
				// Read of a stream s.last stays what Start left, because the device can have
				// gone silent since, and only a half window shows that it goes on.
				here, ran := s.positionNow()
				s.setQueue(here.unread)
				if ran {
					s.run = here
					err = s.judge(here)
				}
				if recoveries > 0 && err == nil {
					s.countLost(brk, slept, n, here)
				}
			} else {
				s.noteQueue(returned, n)
				err = s.checkShortfall(entered, n)
			}
			if err != nil {
				return 0, err
			}
			return n, nil
		}
		// Only errnos Recover can act on count against the budget; anything
		// else (a Close, an unplug, a state error) is classified at once.
		if s.closed.Load() || !alsa.IsRecoverable(err) {
			return 0, s.terminalError(fmt.Errorf("capture: READI_FRAMES: %w", err))
		}
		stall := errors.Is(err, unix.EIO)
		if recoveries == maxRecoveriesWithoutData || (stall && stalls == maxStallRestarts) {
			return 0, s.verdict(deviceDisconnected(s.pcm), &StallError{Recoveries: recoveries, Err: err})
		}
		if stall {
			stalls++
		}
		if recoveries == 0 {
			var stopped bool
			brk, stopped = s.breakPoint(stall)
			s.endRun(brk, stopped)
		}
		recoveries++
		if rerr := s.pcm.Recover(err); rerr != nil {
			// A recovery ioctl failed: a concurrent Close fails it with EBADF, an
			// unplug with ENODEV, or, while the driver is still disconnecting, with
			// an errno removalConfirmed confirms (see terminalError).
			return 0, s.terminalError(rerr)
		}
		s.xruns.Add(1)
	}
}

// endRun ends the current run of the shortfall check at brk, where delivery broke
// (see breakPoint). At a known stop the device had captured the frames returned
// until then plus the ones unread there, and the run counts towards the half window.
// Without a known stop (a stall, a stamp that is not the stop, a failed STATUS, a
// suspend that follows an overrun) nothing says how long the device ran, so this run is
// dropped and the ones before it stay.
func (s *Stream) endRun(brk position, stopped bool) {
	if s.run.at != 0 && stopped {
		s.ran = s.ranUntil(brk)
		s.ran.stops++
	}
	s.run, s.short = position{}, shortage{}
}

// span is a stretch of run time: how long the device ran, what it captured meanwhile,
// and how many stops are in it.
type span struct{ ns, frames, stops int64 }

// shortage is a point in the open run and the frames the device had captured in it by then.
type shortage struct{ at, captured int64 }

// ranUntil returns what this half window holds until p, a position in the open run.
func (s *Stream) ranUntil(p position) span {
	return span{s.ran.ns + p.at - s.run.at, s.ran.frames + p.unread - s.run.unread, s.ran.stops}
}

// checkShortfall accounts n frames returned by a successful ReadI that was entered
// at entered and, once a half window is full, has judge look for a device that
// captures fewer frames than its rate. A run goes from one position of the stream to
// another, or to the stop that ends it (endRun), and a half window adds runs up, so
// overruns that come more often than the window do not restart the check. The time
// between runs is not judged: the caller was away or the system asleep.
//
// A run opens at the first successful read, not at Open or Start: a stream read
// without Start, or one that sat idle before its first Read, would otherwise look
// like a long stretch with nothing delivered. It starts at the position STATUS gives
// after that read, and so does a run after a recovery (see Read).
//
// The frames a slow consumer has not read yet are not missing, so STATUS also gives the
// position at the end of every half window. Neither the frames returned nor the time
// tell how many wait: a consumer that reads by its own clock falls behind a device that
// is a little faster without a sign of it. When STATUS gives no position, nothing says
// how long the device ran, and the run is dropped. The next one opens at the entry of a
// read, as if nothing waited there, which can only make the device look faster.
//
// A device that is silent right now may have stalled. The read timeout finds that, up to
// three ReadI after the ring is empty, and one restart may cure it. So when the open run
// lacks more than a period, the half window ends there only once the device is seen to go
// on, which STATUS tells in every Read until then.
func (s *Stream) checkShortfall(entered int64, n int) error {
	if s.run.at == 0 {
		s.run = position{at: entered, unread: -int64(n)}
		return nil
	}
	s.run.unread -= int64(n)
	if s.ran.ns+monoNow()-s.run.at < s.window/2 {
		return nil
	}
	here, ran := s.positionNow()
	s.setQueue(here.unread)
	if !ran {
		s.run, s.short = position{}, shortage{}
		return nil
	}
	captured := here.unread - s.run.unread
	switch {
	case s.short.at != 0 && captured == s.short.captured:
		return nil
	case s.short.at != 0:
		here = position{at: s.short.at, unread: s.run.unread + s.short.captured}
	case framesIn(here.at-s.run.at, s.cfg.Rate)-captured > int64(s.cfg.PeriodFrames):
		s.short = shortage{at: here.at, captured: captured}
		return nil
	}
	return s.judge(here)
}

// judge ends the half window at end, a position of the open run, once it is long
// enough. It returns a *ShortfallError when the device fell short of its rate by more
// than the tolerance plus the slack in this half window and the one before: two at a
// time, so that a gap in delivery cannot hide on both sides of a verdict.
//
// The slack is one period for the count at the end and for every stop, because it
// can be up to a period old: a driver may move its pointer once a period, a suspend
// does not update it, and an overrun is stamped only when the driver reports it. The
// price is that every run can hide a period, so a device at 0.65 of its rate goes
// unseen when every run is shorter than about four periods, which takes a buffer of 2
// or 3 periods.
//
// Everything is int64 integer arithmetic, with no allocation on the passing path.
func (s *Stream) judge(end position) error {
	half := s.ranUntil(end)
	if half.ns < s.window/2 {
		return nil
	}
	both := span{s.before.ns + half.ns, s.before.frames + half.frames, s.before.stops + half.stops}
	s.before, s.ran, s.short = half, span{}, shortage{}
	s.run, s.last = end, end
	expected := framesIn(both.ns, s.cfg.Rate)
	slack := (both.stops + 1) * int64(s.cfg.PeriodFrames)
	if both.ns < s.window || both.frames+slack >= expected-expected*shortfallTolPercent/100 {
		return nil
	}
	return s.verdict(deviceDisconnected(s.pcm), &ShortfallError{
		Rate: s.cfg.Rate, Window: time.Duration(both.ns), Expected: expected, Delivered: both.frames,
		PeriodFrames: s.cfg.PeriodFrames, Periods: s.cfg.Periods, BufferFrames: s.cfg.BufferFrames,
	})
}

// positionNow asks STATUS for the capture position right after a successful ReadI. at
// is 0 when STATUS fails. ran reports whether the device ran until then: not when it
// has stopped at a time the driver does not give. A process that is paused between the
// clock and STATUS asks again, so that the two belong together to within a period.
//
// It runs only at the first read of an epoch and at the end of a half window of the
// shortfall check. READI_FRAMES' own pointer update would already have raised an overrun
// due at its entry, and the read just took some frames, so this STATUS can raise one only
// if the ring refilled to the buffer since (a pause, or a first read of a few frames
// landing almost exactly a buffer late), at most a period before the next interrupt
// would.
func (s *Stream) positionNow() (here position, ran bool) {
	for range 3 {
		now := monoNow()
		st, err := s.pcm.Status()
		if err != nil {
			return position{}, false
		}
		after := monoNow()
		if s.isStop(st, after) {
			return position{at: st.Trigger, unread: st.Avail}, true
		}
		here = position{at: now, unread: st.Avail}
		if !st.Running || after-now <= nsIn(int64(s.cfg.PeriodFrames), s.cfg.Rate) {
			return here, st.Running
		}
	}
	return here, false
}

// terminalError maps an error that ends Start or Read onto the public errors.
// A Close always wins: Close sets s.closed before pcm.Close, which covers the
// EBADFD that Close's DROP gives a parked read, and EBADF is a closed PCM
// refusing the ioctl. Device-gone errnos become ErrDeviceGone. An errno a
// removal in progress can produce goes to removalConfirmed. Anything else is
// returned unchanged.
func (s *Stream) terminalError(err error) error {
	if s.closed.Load() || errors.Is(err, unix.EBADF) {
		return ErrClosed
	}
	if alsa.IsDeviceGone(err) {
		return ErrDeviceGone
	}
	return s.verdict(removalConfirmed(s.pcm, err), err)
}

// verdict returns the error that ends Start or Read after a probe of the device: err,
// unless the probe showed the device gone (ErrDeviceGone, retire it). s.closed is
// checked after the probe, because a Close racing it fails the probe with EBADF, and a
// Close always wins. A stalled or a short device is probed too: a USB device can die
// during a burst of overruns or stalls without READI_FRAMES ever returning ENODEV or
// EBADFD.
func (s *Stream) verdict(gone bool, err error) error {
	switch {
	case s.closed.Load():
		return ErrClosed
	case gone:
		return ErrDeviceGone
	default:
		return err
	}
}

// The removal windows settleProbe waits out: snd-usb-audio's disconnect
// sets chip->shutdown, waits for the callers inside snd_usb_lock_shutdown to
// drop their references, and only then calls snd_card_disconnect; the USB core
// marks the device NOTATTACHED before it tells the driver at all. Both are
// expected to take milliseconds (not measured), so ten 10 ms steps leave about
// an order of magnitude of margin while keeping the delay of a genuine
// non-removal error short. The step matches the RESUME retry wait and bounds how
// long a Close during the wait goes unseen. settleSleep is a test seam.
//
// A control transfer fails earlier, as soon as the device is gone and before the
// kernel knows. Behind a hub the kernel learns of it from the hub's status
// endpoint, which high-speed hubs usually have polled every 256 ms (bInterval
// 12; by specification, not measured), so controls wait up to 400 ms, which
// leaves margin for the disconnect itself.
const (
	settleWaits    = 10
	ctlSettleWaits = 40
	settleStep     = 10 * time.Millisecond
)

var settleSleep = func() { time.Sleep(settleStep) }

// removalConfirmed reports whether err, from an ioctl on p, is a device removal.
// Three errnos can be one, from windows in which the PVERSION probe still
// answers: between chip->shutdown and snd_card_disconnect snd-usb-audio fails
// HW_PARAMS and PREPARE with EIO (snd_usb_lock_shutdown) and START with EBADFD
// (snd_usb_endpoint_start), and once the USB core marks the device NOTATTACHED,
// before the driver's disconnect runs, START fails with EPIPE (usb_submit_urb
// returns ENODEV, which the endpoint code reports as EPIPE). EBADFD is also what
// a parked READI_FRAMES gets once the PCM is DISCONNECTED, which the first probe
// already sees. It must run before p is closed: a probe on a closed PCM fails with
// EBADF, which does not read as gone. An error no probe confirms returns false,
// and the caller returns it unchanged.
func removalConfirmed(p prober, err error) bool {
	if !errors.Is(err, unix.EBADFD) && !errors.Is(err, unix.EIO) && !errors.Is(err, unix.EPIPE) {
		return false
	}
	return probeShowsGone(settleProbe(p, settleWaits))
}

// settleProbe probes p, and while the probe answers waits settleStep and probes
// again, up to maxWaits times. It returns the first probe error, or nil when
// every probe answered. Any probe failure ends the wait, including the EBADF a
// Close causes through the guard on the fd, so a Close is seen within one step.
func settleProbe(p prober, maxWaits int) error {
	for waits := 0; ; waits++ {
		if err := p.Probe(); err != nil || waits >= maxWaits {
			return err
		}
		settleSleep()
	}
}

// prober is the one method settleProbe and deviceDisconnected need; the seams of
// the stream (pcm), the capability queries (ratePCM) and the controls (ctlHandle)
// satisfy it.
type prober interface{ Probe() error }

// deviceDisconnected reports whether one PVERSION probe shows the device gone.
// It is called on a Stream's pcm for a stall and for a shortfall.
func deviceDisconnected(p prober) bool {
	return probeShowsGone(p.Probe())
}

// probeShowsGone reports whether a failed PVERSION probe shows the device gone:
// ENODEV/ENXIO/ENOENT (the card's file operations were shut down) or EBADFD (the
// PCM alone is DISCONNECTED). EBADF (closed) and success (nil) are not
// disconnects.
func probeShowsGone(perr error) bool {
	return alsa.IsDeviceGone(perr) || errors.Is(perr, unix.EBADFD)
}

// Xruns returns the number of capture discontinuities recovered so far:
// overruns, resumes after a system suspend, and restarted stalls. LostFrames
// gives their length, on Linux only.
func (s *Stream) Xruns() uint64 { return s.xruns.Load() }

// Close stops and closes the stream. It is idempotent and may be called from
// another goroutine: it wakes a Read parked in the driver, which then returns
// ErrClosed, and waits for any ioctl already in flight on the device to finish
// before releasing the fd, so the fd is never closed under a live ioctl. It does
// not wait for Read itself to return: a Read between ioctls (for example waiting
// between RESUME retries after a system suspend, or waiting for a removal to
// show) sees the closed stream at its next ioctl and returns ErrClosed.
func (s *Stream) Close() error {
	if s.closed.Swap(true) {
		return nil
	}
	return s.pcm.Close()
}

func alsaFormat(f Format) (uint32, error) {
	switch f {
	case FormatS16LE:
		return alsa.FormatS16LE, nil
	case FormatS24LE:
		return alsa.FormatS24LE, nil
	case FormatS243LE:
		return alsa.FormatS243LE, nil
	case FormatS32LE:
		return alsa.FormatS32LE, nil
	case FormatF32LE:
		return alsa.FormatFloatLE, nil
	default:
		return 0, &ConfigError{Field: fieldFormat, Reason: "must be s16, s24_le, s24_3le, s32, or f32"}
	}
}

// translateOpenError converts the errors the open-and-negotiate path can return
// into the public typed errors so callers never import internal/alsa: an
// unsupported rate becomes *BadRateError, an unsupported channel/format
// combination becomes *BadFormatError (with the channel range the device
// accepts), a period geometry the device refuses or cannot allocate becomes
// *GeometryError, a device held by another application becomes ErrDeviceInUse,
// and a device that is missing or was removed becomes ErrDeviceGone. channels
// and format come from the requested Config so the public *BadFormatError
// carries them. The EBUSY and device-gone mapping mirrors translateQueryError so
// Open and SupportedRates classify a busy or lost device the same way. Anything
// else is returned unchanged.
func translateOpenError(err error, channels int, format Format) error {
	if bre, ok := errors.AsType[*alsa.BadRateError](err); ok {
		return &BadRateError{Requested: bre.Requested, Min: bre.Min, Max: bre.Max}
	}
	if bfe, ok := errors.AsType[*alsa.BadFormatError](err); ok {
		return &BadFormatError{Channels: channels, Format: format, MinChannels: bfe.MinChannels, MaxChannels: bfe.MaxChannels}
	}
	if ge, ok := errors.AsType[*alsa.GeometryError](err); ok {
		return &GeometryError{Rate: ge.Rate, PeriodFrames: ge.PeriodFrames, Periods: ge.Periods, Err: ge.Err}
	}
	if errors.Is(err, unix.EBUSY) {
		return ErrDeviceInUse
	}
	if alsa.IsDeviceGone(err) {
		return ErrDeviceGone
	}
	return err
}
