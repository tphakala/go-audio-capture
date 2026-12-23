//go:build windows && (amd64 || arm64)

package wasapi

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/tphakala/go-audio-capture/internal/samplerate"
)

// ErrClosed is returned by Negotiate, SupportedRates, Start and Read after Close has
// been called (including when Close unblocks a parked Read). The public layer maps it
// to capture.ErrClosed in Stream.Start and Stream.Read, where the Close can come from
// another goroutine.
var ErrClosed = errors.New("wasapi: stream closed")

const (
	// waitStep is the longest single wait for the audio event. It exceeds the
	// longest period initializeStream asks for (maxPeriod).
	waitStep = time.Second
	// stallBound is how long one Read may go without a frame. Windows can take
	// over 2 s to report an unplug (measured on a USB device: the endpoint stays
	// active and GetBuffer empty meanwhile), so a much shorter bound would report
	// an unplug as a stall.
	stallBound = 5 * time.Second
)

// While an endpoint is being unplugged it refuses every format before its state
// changes (measured for up to 59 ms on a USB device), and Initialize fails with
// AUDCLNT_E_UNSUPPORTED_FORMAT or ERROR_BUSY. stillTakes checks every settleStep
// until settleBound has passed.
const (
	settleStep  = 10 * time.Millisecond
	settleBound = 200 * time.Millisecond
)

// Stream periods in the 100 ns units of REFERENCE_TIME.
const (
	fallbackPeriod = 10 * 10_000  // 10 ms, when the endpoint reports no period
	maxPeriod      = 500 * 10_000 // 500 ms, where the search for a longer period ends
)

// Indices into Client.events, and what waitEvents returns for them.
const (
	eventAudio = 0 // auto-reset: signaled when a buffer is ready
	eventClose = 1 // manual-reset: signaled by Close
)

// Test seams: the wait on the two events, and the clock of the no-frames bound.
var (
	waitEvents = windows.WaitForMultipleObjects
	clockNow   = time.Now
)

// Client is an exclusive-mode WASAPI capture client over one endpoint. Read is
// single-consumer; Close may be called from another goroutine to unblock a
// parked Read.
type Client struct {
	device  unsafe.Pointer // IMMDevice (kept to activate the client again and for GetState)
	client  unsafe.Pointer // IAudioClient
	capture unsafe.Pointer // IAudioCaptureClient (nil until Negotiate)

	// events is an array here rather than a slice built per wait: passed through
	// the waitEvents variable, that slice would be a heap allocation.
	events [2]windows.Handle

	neg Negotiated
	// carryBuf retains whole-frame overflow from a packet larger than the caller's
	// buffer; the still-unread bytes are carryBuf[carryOff:]. It is reset with
	// carryBuf[:0] (not resliced past carryOff) so a fresh overflow appends into
	// the retained capacity instead of allocating, which makes Read amortized zero-alloc
	// even when the caller under-sizes its buffer (only the first overflow, and any
	// growth past the retained capacity, allocates).
	carryBuf []byte
	carryOff int

	nextPos uint64  // monotonic high-water mark of delivered device frames, for overlap/gap detection
	havePos bool    // whether nextPos has been seeded by the first packet
	posLive bool    // whether devicePosition has demonstrated a forward advance (arms overlap-skip)
	unheard bool    // whether nextPos was seeded by a packet that fill did not deliver
	lastHR  hresult // what the last GetBuffer returned, for stallError

	// timedOut is whether the last wait of the current Read ended without an event,
	// so that fill does not take what GetBuffer returns next for announced audio.
	timedOut bool

	// getPacketFn/releaseFn are the IAudioCaptureClient seam fill() drives, and
	// stateFn is IMMDevice::GetState; production wires the real calls, tests
	// inject fakes.
	getPacketFn func() (capturePacket, hresult)
	releaseFn   func(frames uint32)
	stateFn     func() (uint32, error)

	mu       sync.Mutex // serializes buffer access against Close teardown
	closed   atomic.Bool
	readerWG sync.WaitGroup // tracks an in-flight Read or SupportedRates, so Close waits before it closes the event handles and releases the COM objects

	diag captureDiag // device-position evidence, dumped by Close under GAC_WASAPI_DIAG (updated under mu)
}

// capturePacket is one IAudioCaptureClient::GetBuffer result. data aliases the
// WASAPI buffer (valid until releaseFn) and is nil for a SILENT or empty packet.
type capturePacket struct {
	data   []byte
	frames uint32
	flags  uint32
	devPos uint64
}

// Open resolves an endpoint (id, or "" / "default" for the default capture
// endpoint) and activates its IAudioClient. The returned Client is not yet
// negotiated; call Negotiate, then Start, then Read.
func Open(id string) (*Client, error) {
	enum, err := createEnumerator()
	if err != nil {
		return nil, err
	}
	defer release(enum)

	dev, err := resolveDevice(enum, id)
	if err != nil {
		return nil, err
	}
	client, err := activateAudioClient(dev)
	if err != nil {
		release(dev)
		return nil, err
	}
	c := &Client{device: dev, client: client}
	c.getPacketFn = c.getPacket
	c.releaseFn = c.releaseBuffer
	c.stateFn = c.deviceState
	return c, nil
}

// Negotiate configures exclusive-mode capture at the exact rate, channel count,
// and sample format, or fails with a typed error (*BadRateError for an unsupported
// rate, *BadFormatError for an unsupported channel/format combo, or a sentinel-
// wrapped HRESULT for exclusive-disallowed / access-denied / device-in-use /
// device-gone). findFormat picks the valid bits, channel mask and header form, and
// ValidBits reports the width. On success the endpoint is initialized event-driven
// and prepared; call Start. On error the Client may hold partially initialized
// state or have lost its IAudioClient, so the caller must still call Close
// (idempotent), and may call nothing else. The sole caller (the public Stream)
// does this.
//
// Call it once, before another goroutine uses the Client: it holds c.mu to the end,
// so a Read, Start or Close would wait for the whole search, and it can replace the
// IAudioClient that a SupportedRates in progress uses.
func (c *Client) Negotiate(rate, channels int, sf SampleFormat) (Negotiated, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed.Load() {
		return Negotiated{}, ErrClosed
	}
	format, err := openFormat(c, rate, channels, sf)
	if err != nil {
		return Negotiated{}, err
	}

	evt, err := windows.CreateEvent(nil, 0, 0, nil) // auto-reset
	if err != nil {
		return Negotiated{}, err
	}
	closeEvt, err := windows.CreateEvent(nil, 1, 0, nil) // manual-reset
	if err != nil {
		_ = windows.CloseHandle(evt)
		return Negotiated{}, err
	}
	c.events = [2]windows.Handle{eventAudio: evt, eventClose: closeEvt}

	if hr := c.setEventHandle(evt); hr.failed() {
		return Negotiated{}, &hresultError{Op: "SetEventHandle", HR: hr}
	}
	capClient, hr := c.getCaptureClient()
	if hr.failed() {
		return Negotiated{}, &hresultError{Op: "GetService(IAudioCaptureClient)", HR: hr}
	}
	c.capture = capClient

	frames, err := c.bufferFrames()
	if err != nil {
		return Negotiated{}, err
	}
	bufFrames := int(frames)
	c.neg = Negotiated{
		Rate: rate, Channels: channels, Bits: sf.Bits(), ValidBits: int(format.wValidBitsPerSample),
		PeriodFrames: bufFrames, Periods: 1, BufferFrames: bufFrames,
	}
	return c.neg, nil
}

// formatOpener is the part of Client that openFormat drives.
type formatOpener interface {
	formatProber
	streamInitializer
}

// openFormat initializes the stream with the header findFormat picks for the
// request, and returns that header. An Initialize failure that fits no sentinel is
// confirmed like a refusal, because an endpoint that is being unplugged can cause it.
func openFormat(c formatOpener, rate, channels int, sf SampleFormat) (*waveFormatExtensible, error) {
	f, err := findFormat(c, rate, channels, sf)
	if err != nil {
		return nil, err
	}
	err = initializeStream(c, f)
	if he, ok := errors.AsType[*hresultError](err); ok && he.Unwrap() == nil {
		// The endpoint took this header a moment ago, so a failure that names no
		// cause can be an unplug whose state change is still to come.
		if gone := stillTakes(c, f); errors.Is(gone, ErrDeviceGone) {
			err = gone
		}
	}
	if err != nil {
		return nil, err
	}
	return f, nil
}

// streamInitializer is the part of Client that initializeStream drives, so its
// retries can be tested without an endpoint.
type streamInitializer interface {
	devicePeriods() (defPer, minPer int64, err error)
	initialize(f *waveFormatExtensible, dur int64) hresult
	bufferFrames() (uint32, error)
	reactivate() error
}

// initializeStream initializes c for f at the endpoint's DEFAULT device period,
// or its minimum if that is longer. The minimum alone (e.g. 3 ms) is too tight
// for the single-GetBuffer-per-event capture loop at high sample rates: the loop
// cannot service each buffer before the next arrives, so the device overruns and
// drops frames (seen as ~60% loss at 192 kHz). The default (~10 ms) trades a few
// ms of latency for gap-free capture.
//
// A period below what the endpoint takes at this format is refused with
// AUDCLNT_E_INVALID_DEVICE_PERIOD and doubled, up to maxPeriod; one that is not
// aligned is replaced once by the aligned size the failed client reports. Every
// retry needs a fresh IAudioClient, because one that failed Initialize cannot be
// initialized again.
func initializeStream(c streamInitializer, f *waveFormatExtensible) error {
	defPer, minPer, err := c.devicePeriods()
	if err != nil {
		return err
	}
	dur := max(defPer, minPer)
	if dur <= 0 {
		dur = fallbackPeriod // doubling zero would never end
	}
	hr := c.initialize(f, dur)
	for hr == hrInvalidDevicePeriod && dur < maxPeriod {
		dur = min(2*dur, maxPeriod)
		if err := c.reactivate(); err != nil {
			return err
		}
		hr = c.initialize(f, dur)
	}
	if hr == hrBufferSizeNotAligned {
		aligned, err := c.bufferFrames()
		if err != nil {
			return err
		}
		dur = int64(10000.0*1000.0/float64(f.nSamplesPerSec)*float64(aligned) + 0.5)
		if err := c.reactivate(); err != nil {
			return err
		}
		hr = c.initialize(f, dur)
	}
	if hr.failed() {
		return &hresultError{Op: "IAudioClient::Initialize", HR: hr}
	}
	return nil
}

// formatProber is the part of Client that the format search drives, so it can be
// tested without an endpoint.
type formatProber interface {
	isFormatSupported(f *waveFormatExtensible) hresult
	defaultFormat() []byte
	checkActive() error
	settleSleep(d time.Duration)
}

// refusesFormat reports whether h, from IsFormatSupported, says that the endpoint
// does not take the format.
func (h hresult) refusesFormat() bool {
	return h == sFALSE || h == hrUnsupportedFormat || h == hrInvalidArg
}

// errRefused is the answer of firstAccepted when the endpoint refused every layout,
// and of stillTakes when it refused the header to the end and stayed active.
var errRefused = errors.New("wasapi: format refused")

// findFormat returns the header the endpoint takes for the exact rate, channel
// count and sample format. It tries the usual layouts, then the ones the default
// format adds and the plain header. If all are refused, it asks for all of them at
// other rates (sweepRates): if some rate works, the requested rate was the problem
// (*BadRateError with the working range), otherwise the channel/format combo is
// unsupported (*BadFormatError). Either is confirmed first, because an endpoint
// that is being unplugged refuses everything (stillTakes).
func findFormat(p formatProber, rate, channels int, sf SampleFormat) (*waveFormatExtensible, error) {
	if channels < 1 || channels > math.MaxUint16 {
		// The header holds the count in 16 bits, so it would ask for another one.
		return nil, &BadFormatError{Rate: rate, Channels: channels, Format: sf}
	}
	layouts := usualLayouts(channels, sf)
	f, err := firstAccepted(p, rate, channels, sf, layouts)
	if !errors.Is(err, errRefused) {
		return f, err
	}
	raw := p.defaultFormat()
	extra := extraLayouts(channels, sf, layouts, raw)
	f, err = firstAccepted(p, rate, channels, sf, extra)
	if !errors.Is(err, errRefused) {
		return f, err
	}
	rates, err := acceptedRates(p, channels, sf, append(layouts, extra...), raw)
	if err != nil {
		return nil, err
	}
	if len(rates) == 0 {
		return nil, confirmRefusal(p, raw, &BadFormatError{Rate: rate, Channels: channels, Format: sf})
	}
	return nil, &BadRateError{Requested: rate, Min: rates[0], Max: rates[len(rates)-1]}
}

// confirmRefusal returns refusal, the *BadFormatError for an endpoint that took
// nothing, or an error that says why its refusals prove nothing. The endpoint is
// asked for raw, its own default format (stillTakes). refusal stands when it takes
// that at once, or stays active to the end while it refuses that or has none that a
// driver can be given.
func confirmRefusal(p formatProber, raw []byte, refusal error) error {
	if err := stillTakes(p, passableHeader(raw)); err != nil && !errors.Is(err, errRefused) {
		return fmt.Errorf("wasapi: refusal not confirmed: %w", err)
	}
	return refusal
}

// stillTakes returns nil when the endpoint takes f, its default format or a header
// it took before, at the first ask. An endpoint that is being unplugged refuses
// every format until its state changes, so after a refusal the state is checked,
// every settleStep for up to settleBound. The error wraps ErrDeviceGone once the
// endpoint is no longer active, and errRefused when it refuses f to the end. Taking
// f after a refusal is an error too: the endpoint may have refused other formats for
// the same reason. A nil f counts as refused.
func stillTakes(p formatProber, f *waveFormatExtensible) error {
	var err error
	for waited := time.Duration(0); ; waited += settleStep {
		hr := hrUnsupportedFormat
		if f != nil {
			hr = p.isFormatSupported(f)
		}
		if hr == sOK {
			return err // nil at the first ask
		}
		err = &hresultError{Op: "IsFormatSupported", HR: hr}
		if !hr.refusesFormat() {
			return err
		}
		if gone := p.checkActive(); gone != nil {
			return gone
		}
		if waited >= settleBound {
			return fmt.Errorf("%w: %w", errRefused, err)
		}
		p.settleSleep(settleStep)
	}
}

// firstAccepted returns the header of the first layout the endpoint takes, or
// errRefused. An HRESULT that is neither S_OK nor a refusal, such as a lost
// device, ends the search and is returned.
func firstAccepted(p formatProber, rate, channels int, sf SampleFormat, layouts []layout) (*waveFormatExtensible, error) {
	for _, l := range layouts {
		f := pcmFormat(rate, channels, sf, l)
		switch hr := p.isFormatSupported(f); {
		case hr == sOK:
			return f, nil
		case !hr.refusesFormat():
			return nil, &hresultError{Op: "IsFormatSupported", HR: hr}
		}
	}
	return nil, errRefused
}

// sweepRates lists the rates to ask an endpoint for, in ascending order: the standard
// ones and that of raw, its default format. A device with one rate of its own has that
// as the default.
func sweepRates(raw []byte) []int {
	def := rawHeader(raw)
	if def == nil {
		return samplerate.Standard
	}
	rate := int(def.nSamplesPerSec)
	i, found := slices.BinarySearch(samplerate.Standard, rate)
	if found {
		return samplerate.Standard
	}
	return slices.Insert(slices.Clone(samplerate.Standard), i, rate)
}

// acceptedRates returns the rates out of sweepRates(raw) at which the endpoint takes
// any of the layouts, none when it takes nothing. An endpoint unplugged during the
// sweep refuses the remaining rates, which would shorten the list, so there is one
// only if the endpoint still takes the last header it took.
func acceptedRates(p formatProber, channels int, sf SampleFormat, layouts []layout, raw []byte) ([]int, error) {
	var rates []int
	var last *waveFormatExtensible
	for _, r := range sweepRates(raw) {
		f, err := firstAccepted(p, r, channels, sf, layouts)
		if errors.Is(err, errRefused) {
			continue
		}
		if err != nil {
			return nil, err
		}
		rates, last = append(rates, r), f
	}
	if last == nil {
		return nil, nil
	}
	if err := stillTakes(p, last); err != nil {
		return nil, fmt.Errorf("wasapi: rates not confirmed: %w", err)
	}
	return rates, nil
}

// SupportedRates returns the rates, in ascending order, at which the endpoint takes
// the channel count and sample format in exclusive mode, out of the standard rates
// and that of its default format. There is at least one when err is nil: an endpoint
// that takes none gives a *BadFormatError with Rate 0. It does not hold up a Read in
// another goroutine. A Close during the call waits for it, and the result is then
// ErrClosed.
func (c *Client) SupportedRates(channels int, sf SampleFormat) ([]int, error) {
	c.mu.Lock()
	if c.closed.Load() {
		c.mu.Unlock()
		return nil, ErrClosed
	}
	c.readerWG.Add(1) // under c.mu, as in Read
	c.mu.Unlock()
	defer c.readerWG.Done()
	rates, err := supportedRates(c, channels, sf)
	if c.closed.Load() {
		return nil, ErrClosed
	}
	return rates, err
}

// supportedRates asks for every layout findFormat would try, at each rate of
// sweepRates.
func supportedRates(p formatProber, channels int, sf SampleFormat) ([]int, error) {
	if channels < 1 || channels > math.MaxUint16 {
		// As in findFormat: the header would ask for another count.
		return nil, &BadFormatError{Channels: channels, Format: sf}
	}
	layouts := usualLayouts(channels, sf)
	raw := p.defaultFormat()
	layouts = append(layouts, extraLayouts(channels, sf, layouts, raw)...)
	rates, err := acceptedRates(p, channels, sf, layouts, raw)
	if err == nil && len(rates) == 0 {
		err = confirmRefusal(p, raw, &BadFormatError{Channels: channels, Format: sf})
	}
	return rates, err
}

// Start begins capture (IAudioClient::Start). It holds c.mu so it cannot race a
// concurrent Close that nils the COM pointers.
func (c *Client) Start() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed.Load() || c.client == nil {
		return ErrClosed
	}
	r, _, _ := syscall.SyscallN(methodAddr(c.client, mClientStart), uintptr(c.client))
	if h := hresult(uint32(r)); h.failed() {
		return &hresultError{Op: "IAudioClient::Start", HR: h}
	}
	return nil
}

// Read fills buf with whole interleaved frames and returns the number of frames
// read plus whether audio is missing before them (which the caller counts as an
// xrun). It blocks until at least one frame is available. It returns ErrClosed
// when Close is called (unblocking a parked Read), an error that wraps
// ErrDeviceGone when the endpoint is invalidated, or when no frame arrives and it is
// no longer active, and one that wraps ErrStalled after stallBound without a frame.
// buf must be a whole number of frames.
func (c *Client) Read(buf []byte) (frames int, discontinuity bool, err error) {
	frameBytes := c.neg.blockAlign()
	if frameBytes == 0 || len(buf) < frameBytes {
		return 0, false, nil
	}
	// Register as the active reader under c.mu so Close waits for this Read to
	// exit before it closes the event handles passed to WaitForMultipleObjects.
	// Setting c.closed under c.mu in Close makes every Add happen-before Close's
	// Wait, so there is no Add-after-Wait race.
	c.mu.Lock()
	if c.closed.Load() {
		c.mu.Unlock()
		return 0, false, ErrClosed
	}
	c.readerWG.Add(1)
	c.mu.Unlock()
	defer c.readerWG.Done()

	// Read returns with the first frame, so the time without one starts here.
	var idle time.Duration
	last := clockNow()
	c.timedOut = false
	for {
		c.mu.Lock()
		if c.closed.Load() {
			c.mu.Unlock()
			return 0, false, ErrClosed
		}
		n, disc, err := c.fill(buf)
		if n == 0 && err == nil && (c.timedOut || idle >= stallBound) {
			err = c.checkActive()
		}
		c.mu.Unlock()
		switch {
		case err != nil:
			return 0, false, err
		case n > 0:
			return n, disc, nil
		case idle >= stallBound:
			return 0, false, c.stallError()
		}

		// Nothing available yet: wait for the next buffer or for Close.
		w, err := waitEvents(c.events[:], false, uint32(waitStep.Milliseconds()))
		if c.closed.Load() {
			return 0, false, ErrClosed
		}
		if err != nil {
			return 0, false, err
		}
		c.timedOut = w == uint32(windows.WAIT_TIMEOUT)
		// A round that took longer than one wait was a system suspend or a paused
		// process, not a silent device, so it counts as one wait.
		now := clockNow()
		idle += min(now.Sub(last), waitStep)
		last = now
	}
}

// checkActive returns an error that wraps ErrDeviceGone when the endpoint is no
// longer active. On a running stream call it only once GetBuffer has yielded no
// frames: a stream on an endpoint the user disabled can go on delivering. Any other
// failure of GetState says nothing either way, so the caller's bound decides. The
// caller holds c.mu or is counted in readerWG, so that Close does not release the
// endpoint meanwhile.
func (c *Client) checkActive() error {
	state, err := c.stateFn()
	switch {
	case errors.Is(err, ErrDeviceGone):
		return err
	case err == nil && state != deviceStateActive:
		return fmt.Errorf("wasapi: IMMDevice::GetState: state 0x%X: %w", state, ErrDeviceGone)
	default:
		return nil
	}
}

// stallError is the error of a Read that got no frame for stallBound. It names
// the last GetBuffer failure when there was one.
func (c *Client) stallError() error {
	if c.lastHR.failed() {
		return fmt.Errorf("%w: %w", ErrStalled, &hresultError{Op: opGetBuffer, HR: c.lastHR})
	}
	return ErrStalled
}

// fill serves any carry-over, then reads exactly ONE GetBuffer packet into buf.
// It does not block and the caller holds c.mu.
//
// Exclusive event-driven capture presents at most one buffer per audio-ready
// event, so fill reads a single packet rather than looping until
// AUDCLNT_S_BUFFER_EMPTY: that shared-mode drain idiom makes some drivers
// (notably Creative's) re-present an already-delivered buffer, which the loop
// then delivered twice (a backward devicePosition jump). fill instead uses the
// packet's devicePosition as ground truth: a packet behind the expected position
// is an overlap whose already-delivered prefix is skipped, and a packet ahead is
// a gap (the device dropped frames on an overrun) reported as a discontinuity.
// This keeps delivered frames equal to the device's own advance on every driver.
func (c *Client) fill(buf []byte) (frames int, discontinuity bool, err error) {
	frameBytes := c.neg.blockAlign()
	whole := (len(buf) / frameBytes) * frameBytes
	n := 0

	if c.carryOff < len(c.carryBuf) {
		m := copy(buf[:whole], c.carryBuf[c.carryOff:])
		c.carryOff += m
		n += m
		if c.carryOff >= len(c.carryBuf) {
			// Fully drained: reset to length 0 (keeping capacity) so the next
			// overflow append reuses this backing array rather than allocating.
			c.carryBuf = c.carryBuf[:0]
			c.carryOff = 0
		}
		if n == whole {
			return n / frameBytes, false, nil
		}
	}

	pkt, hr := c.getPacketFn()
	c.lastHR = hr
	switch {
	case hr == hrBufferEmpty || hr == hrBufferError:
		// BUFFER_ERROR is exclusive mode's "no packet was available, wait for the
		// next pass"; Read bounds how long that can go on.
		return n / frameBytes, false, nil
	case hr.failed():
		return n / frameBytes, false, &hresultError{Op: opGetBuffer, HR: hr}
	case pkt.frames == 0:
		c.releaseFn(0)
		return n / frameBytes, false, nil
	}
	c.diag.record(pkt.devPos, pkt.frames, pkt.flags)

	end := pkt.devPos + uint64(pkt.frames)
	// A packet that extends past the high-water mark is a forward advance, which
	// proves devicePosition is live and (stickily) arms overlap-skipping. This is
	// evaluated BEFORE the skip so a packet that both advances and overlaps still
	// gets its overlapping prefix skipped. Some drivers report a constant position
	// (e.g. always 0): they never advance, posLive never arms, and every packet is
	// delivered unless the wait before it timed out, rather than being dropped as
	// a false overlap (which would silence the stream).
	if c.havePos && end > c.nextPos {
		c.posLive = true
	}
	// The DATA_DISCONTINUITY flag counts only while there is no live position to
	// go by, because some drivers set it on every packet. It is undefined on the
	// first packet after Start.
	disc, skip := false, uint32(0)
	switch {
	case c.timedOut && !c.posLive:
		// Some drivers hand out the buffer again without an event. On an HDA
		// endpoint with a stream that was never started, GetBuffer calls alternate
		// between BUFFER_EMPTY and a full buffer of silence with an unmoved
		// position, however long the caller waits (measured). Delivered, it would
		// be made-up audio and would keep Read from ever reaching stallBound. Only
		// an advance of the position tells it from audio, so a first packet found
		// this way is not delivered either: it seeds nextPos, and a device that
		// runs is past it with the next one.
		skip = pkt.frames
		c.unheard = c.unheard || !c.havePos
	case !c.havePos: // first packet: nothing to compare it with
	case !c.posLive:
		disc = pkt.flags&bufferFlagsDataDiscontinuity != 0 && !c.unheard
	case pkt.devPos < c.nextPos: // overlap: skip frames already delivered
		if over := c.nextPos - pkt.devPos; over >= uint64(pkt.frames) {
			skip = pkt.frames // whole packet already delivered
		} else {
			skip = uint32(over)
		}
	case pkt.devPos > c.nextPos: // gap: device dropped frames (overrun)
		disc = true
	}
	if c.unheard && c.posLive {
		disc = true // the device has moved past the packet not delivered, so that was audio
	}
	// nextPos is a monotonic high-water mark; never let a re-presented earlier
	// packet rewind it, which would re-admit already-delivered frames as a fresh
	// region or misread the next contiguous packet as a gap.
	if !c.havePos || end > c.nextPos {
		c.nextPos = end
	}
	c.havePos = true

	if use := pkt.frames - skip; use > 0 {
		off := int(skip) * frameBytes
		pktBytes := int(use) * frameBytes
		copied := min(pktBytes, whole-n)
		if pkt.flags&bufferFlagsSilent != 0 || pkt.data == nil {
			// SILENT: packet memory is undefined; deliver zeros.
			clear(buf[n : n+copied])
		} else {
			copy(buf[n:n+copied], pkt.data[off:off+pktBytes])
		}
		if copied < pktBytes {
			// Overflow beyond the caller's buffer: keep the remainder for the next
			// Read (SILENT contributes zeros). carryBuf is empty here (any prior
			// carry was fully drained above), so these appends into carryBuf[:0]
			// reuse its retained capacity instead of allocating.
			c.carryOff = 0
			if pkt.flags&bufferFlagsSilent != 0 || pkt.data == nil {
				need := pktBytes - copied
				c.carryBuf = slices.Grow(c.carryBuf[:0], need)[:need]
				clear(c.carryBuf)
			} else {
				c.carryBuf = append(c.carryBuf[:0], pkt.data[off+copied:off+pktBytes]...)
			}
		}
		n += copied
		c.unheard = false
	}
	c.releaseFn(pkt.frames)
	return n / frameBytes, disc, nil
}

// opGetBuffer names the call in the errors fill and stallError build.
const opGetBuffer = "IAudioCaptureClient::GetBuffer"

// getPacket calls IAudioCaptureClient::GetBuffer once. The returned data aliases
// the WASAPI buffer and stays valid until releaseBuffer; it is nil for SILENT
// packets.
func (c *Client) getPacket() (capturePacket, hresult) {
	var pData unsafe.Pointer
	var numFrames, flags uint32
	var devPos, qpcPos uint64
	r, _, _ := syscall.SyscallN(methodAddr(c.capture, mCaptureGetBuffer),
		uintptr(c.capture),
		uintptr(unsafe.Pointer(&pData)), uintptr(unsafe.Pointer(&numFrames)),
		uintptr(unsafe.Pointer(&flags)),
		uintptr(unsafe.Pointer(&devPos)), uintptr(unsafe.Pointer(&qpcPos)))
	hr := hresult(uint32(r))
	if hr == hrBufferEmpty || hr.failed() {
		return capturePacket{}, hr
	}
	var data []byte
	if numFrames > 0 && flags&bufferFlagsSilent == 0 && pData != nil {
		data = unsafe.Slice((*byte)(pData), int(numFrames)*c.neg.blockAlign())
	}
	return capturePacket{data: data, frames: numFrames, flags: flags, devPos: devPos}, hr
}

// Negotiated returns the accepted configuration.
func (c *Client) Negotiated() Negotiated { return c.neg }

// Close stops and releases the stream. It is idempotent and unblocks a Read
// parked in WaitForMultipleObjects by signaling the close event, then tears down
// the COM objects under c.mu so it cannot race a concurrent fill.
func (c *Client) Close() error {
	// Set closed under c.mu and wake a parked Read. Doing the Swap under the lock
	// orders it against Read's mu-guarded readerWG.Add, so Wait below cannot race
	// an Add.
	c.mu.Lock()
	if c.closed.Swap(true) {
		c.mu.Unlock()
		return nil
	}
	if h := c.events[eventClose]; h != 0 {
		_ = windows.SetEvent(h) // wake a parked Read
	}
	c.mu.Unlock()

	// Wait for an in-flight Read to observe closed and return before we destroy
	// the event handles it may still be waiting on (closing a handle another
	// thread waits on is Win32 UB, and the integer could be recycled).
	c.readerWG.Wait()

	c.mu.Lock()
	if c.client != nil {
		_, _, _ = syscall.SyscallN(methodAddr(c.client, mClientStop), uintptr(c.client))
	}
	release(c.capture)
	release(c.client)
	release(c.device)
	c.capture, c.client, c.device = nil, nil, nil
	c.mu.Unlock()

	for _, h := range c.events {
		if h != 0 {
			_ = windows.CloseHandle(h)
		}
	}
	c.diag.dump(c.neg.Rate)
	return nil
}

// ---- thin IAudioClient / IAudioCaptureClient wrappers -----------------------

func (c *Client) isFormatSupported(f *waveFormatExtensible) hresult {
	if c.client == nil {
		// reactivate failed, so there is nothing to ask, and stillTakes goes by the
		// endpoint state alone.
		return hrUnsupportedFormat
	}
	var closest unsafe.Pointer
	r, _, _ := syscall.SyscallN(methodAddr(c.client, mClientIsFormatSupported),
		uintptr(c.client), uintptr(shareModeExclusive),
		uintptr(unsafe.Pointer(f)), uintptr(unsafe.Pointer(&closest)))
	if closest != nil {
		coTaskFree(closest)
	}
	return hresult(uint32(r))
}

// deviceState calls IMMDevice::GetState.
func (c *Client) deviceState() (uint32, error) {
	var state uint32
	r, _, _ := syscall.SyscallN(methodAddr(c.device, mDevGetState),
		uintptr(c.device), uintptr(unsafe.Pointer(&state)))
	if h := hresult(uint32(r)); h.failed() {
		return 0, &hresultError{Op: "IMMDevice::GetState", HR: h}
	}
	return state, nil
}

// devicePeriods returns the endpoint's default and minimum period (100-ns units).
func (c *Client) devicePeriods() (defPer, minPer int64, err error) {
	r, _, _ := syscall.SyscallN(methodAddr(c.client, mClientGetDevicePeriod),
		uintptr(c.client), uintptr(unsafe.Pointer(&defPer)), uintptr(unsafe.Pointer(&minPer)))
	if h := hresult(uint32(r)); h.failed() {
		return 0, 0, &hresultError{Op: "IAudioClient::GetDevicePeriod", HR: h}
	}
	return defPer, minPer, nil
}

// settleSleep waits between two checks of stillTakes.
func (c *Client) settleSleep(d time.Duration) { time.Sleep(d) }

// defaultFormat returns the raw header of the endpoint's default format, or nil.
func (c *Client) defaultFormat() []byte { return deviceFormat(c.device) }

func (c *Client) initialize(f *waveFormatExtensible, dur int64) hresult {
	r, _, _ := syscall.SyscallN(methodAddr(c.client, mClientInitialize),
		uintptr(c.client), uintptr(shareModeExclusive), uintptr(streamFlagsEventCallback),
		uintptr(uint64(dur)), uintptr(uint64(dur)), uintptr(unsafe.Pointer(f)), 0)
	return hresult(uint32(r))
}

func (c *Client) bufferFrames() (uint32, error) {
	var frames uint32
	r, _, _ := syscall.SyscallN(methodAddr(c.client, mClientGetBufferSize),
		uintptr(c.client), uintptr(unsafe.Pointer(&frames)))
	if h := hresult(uint32(r)); h.failed() {
		return 0, &hresultError{Op: "IAudioClient::GetBufferSize", HR: h}
	}
	return frames, nil
}

func (c *Client) setEventHandle(evt windows.Handle) hresult {
	r, _, _ := syscall.SyscallN(methodAddr(c.client, mClientSetEventHandle),
		uintptr(c.client), uintptr(evt))
	return hresult(uint32(r))
}

func (c *Client) getCaptureClient() (unsafe.Pointer, hresult) {
	var capClient unsafe.Pointer
	r, _, _ := syscall.SyscallN(methodAddr(c.client, mClientGetService),
		uintptr(c.client), uintptr(unsafe.Pointer(&iidIAudioCaptureClient)), uintptr(unsafe.Pointer(&capClient)))
	return capClient, hresult(uint32(r))
}

func (c *Client) releaseBuffer(frames uint32) {
	_, _, _ = syscall.SyscallN(methodAddr(c.capture, mCaptureReleaseBuffer), uintptr(c.capture), uintptr(frames))
}

// reactivate releases the current IAudioClient and activates a fresh one from
// the retained IMMDevice, for the retries of initializeStream.
func (c *Client) reactivate() error {
	release(c.client)
	client, err := activateAudioClient(c.device)
	if err != nil {
		c.client = nil
		return err
	}
	c.client = client
	return nil
}
