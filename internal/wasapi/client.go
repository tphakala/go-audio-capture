//go:build windows && (amd64 || arm64)

package wasapi

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/tphakala/go-audio-capture/internal/samplerate"
)

// ErrClosed is returned by Negotiate, SupportedRates, Start and Read after Close has
// been called (including when Close unblocks a parked Read). The public layer maps it
// to capture.ErrClosed in Stream.Start and Stream.Read, where the Close can come from
// another goroutine.
var ErrClosed = errors.New("wasapi: stream closed")

const (
	// silenceStep is how long a Read goes without a frame before it also asks for the
	// endpoint state, and the most that one wait counts towards stallBound.
	silenceStep = time.Second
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

// Limits of the period and the buffer in the 100 ns units of REFERENCE_TIME.
const (
	hnsPerSecond   = 10_000_000
	shortestPeriod = hnsPerSecond / 1000 // 1 ms, as on Linux
	fallbackPeriod = 10 * shortestPeriod // when the endpoint reports no period
	longestBuffer  = 2 * hnsPerSecond    // the documented maximum of a timer-driven stream
	longestPeriod  = longestBuffer / 2   // a buffer has at least 2 periods
	mostPeriods    = 63                  // usbaudio.sys refuses a buffer of 64 periods
	periodStep     = 10 * shortestPeriod // a period lengthened for that is a multiple of this
)

// Bounds of the wait between two GetBuffer calls (pollWait).
const (
	minPoll = time.Millisecond
	maxPoll = 250 * time.Millisecond
)

// Client is an exclusive-mode WASAPI capture client over one endpoint. Read is
// single-consumer; Close may be called from another goroutine to unblock a
// parked Read.
type Client struct {
	device  unsafe.Pointer // IMMDevice (kept to activate the client again and for GetState)
	client  unsafe.Pointer // IAudioClient
	capture unsafe.Pointer // IAudioCaptureClient (nil until Negotiate)

	closing chan struct{} // closed by Close, which wakes a waiting Read
	timer   *time.Timer   // reused by Read, so that a wait does not allocate

	neg         Negotiated
	period      time.Duration // the granted period
	longestWait time.Duration // the most that Read waits between two polls
	lastPacket  time.Time     // when GetBuffer last returned new frames, or Start
	// carryBuf retains whole-frame overflow from a packet larger than the caller's
	// buffer; the still-unread bytes are carryBuf[carryOff:]. The next overflow is
	// written from carryBuf[:0] (not resliced past carryOff), so it goes into
	// the retained capacity instead of allocating, which makes Read amortized zero-alloc
	// even when the caller under-sizes its buffer (only the first overflow, and any
	// growth past the retained capacity, allocates).
	carryBuf []byte
	carryOff int

	firstPos uint64  // devicePosition of the first packet
	nextPos  uint64  // monotonic high-water mark of delivered device frames, for overlap/gap detection
	havePos  bool    // whether nextPos has been seeded by the first packet
	posLive  bool    // whether devicePosition has demonstrated a forward advance (arms overlap-skip)
	lastHR   hresult // what the last GetBuffer returned

	loss   lossClock // losses the device position does not show (used by Read only)
	queued int64     // see Queued (used by Read only)

	// getPacketFn/releaseFn are the IAudioCaptureClient seam fill() drives, and
	// stateFn is IMMDevice::GetState; production wires the real calls, tests
	// inject fakes.
	getPacketFn func() (capturePacket, hresult)
	releaseFn   func(frames uint32)
	stateFn     func() (uint32, error)

	mu     sync.Mutex // held for every COM call, so that Close does not release the objects meanwhile
	closed bool       // guarded by mu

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
	c := &Client{device: dev, client: client, closing: make(chan struct{})}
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
// ValidBits reports the width. g is a target: initializeStream moves it to what the
// endpoint takes, and Negotiated reports the result. A *GeometryError means that it
// takes nothing near g. On success the endpoint is initialized timer-driven and
// prepared; call Start. On error the Client may hold partially initialized
// state or have lost its IAudioClient, so the caller must still call Close
// (idempotent), and may call nothing else. The sole caller (the public Stream)
// does this.
//
// Call it once, before another goroutine uses the Client: it holds c.mu to the end, so
// a Start or Close would wait for the whole search, and Read looks at the format before
// it takes the lock.
func (c *Client) Negotiate(rate, channels int, sf SampleFormat, g Geometry) (Negotiated, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return Negotiated{}, ErrClosed
	}
	format, period, err := openFormat(c, rate, channels, sf, g)
	if err != nil {
		return Negotiated{}, err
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
	c.granted(Negotiated{Rate: rate, Channels: channels, Bits: sf.Bits(), ValidBits: int(format.wValidBitsPerSample)}, period, frames)
	return c.neg, nil
}

// granted completes neg with the period and the buffer the endpoint took, and sets how
// Read polls: at least twice per buffer, or the buffer could fill up between two polls.
// No call reports the period. A packet holds the period rounded to frames on every driver
// measured.
func (c *Client) granted(neg Negotiated, period int64, frames uint32) {
	neg.PeriodFrames, neg.BufferFrames = framesIn(period, neg.Rate), int(frames)
	neg.Periods = max(neg.BufferFrames/neg.PeriodFrames, 1)
	c.neg, c.period = neg, time.Duration(period)*100
	c.longestWait = max(min(maxPoll, time.Duration(hnsIn(neg.BufferFrames, neg.Rate))*100/2), minPoll)
}

// formatOpener is the part of Client that openFormat drives.
type formatOpener interface {
	formatProber
	streamInitializer
}

// openFormat initializes the stream with the header findFormat picks for the
// request, and returns that header and the period initializeStream settled on. An
// Initialize failure that fits no sentinel is confirmed like a refusal, because an
// endpoint that is being unplugged can cause it.
func openFormat(c formatOpener, rate, channels int, sf SampleFormat, g Geometry) (f *waveFormatExtensible, period int64, err error) {
	f, err = findFormat(c, rate, channels, sf)
	if err != nil {
		return nil, 0, err
	}
	period, err = initializeStream(c, f, g)
	if he, ok := errors.AsType[*hresultError](err); ok && he.Unwrap() == nil {
		// The endpoint took this header a moment ago, so a failure that names no
		// cause can be an unplug whose state change is still to come.
		if gone := stillTakes(c, f); errors.Is(gone, ErrDeviceGone) {
			err = gone
		}
	}
	if err != nil {
		return nil, 0, err
	}
	return f, period, nil
}

// streamInitializer is the part of Client that initializeStream drives, so its
// retries can be tested without an endpoint.
type streamInitializer interface {
	devicePeriods() (defPer, minPer int64, err error)
	initialize(f *waveFormatExtensible, buffer, period int64) hresult
	reactivate() error
}

// Geometry is the period and buffer to ask the endpoint for. PeriodFrames 0 leaves the
// period to the endpoint. The buffer is to hold BufferFrames and Periods periods,
// whichever is longer, up to longestBuffer.
type Geometry struct{ PeriodFrames, Periods, BufferFrames int }

// hnsIn returns how long frames take at rate in 100 ns units, rounded.
func hnsIn(frames, rate int) int64 {
	return (int64(frames)*hnsPerSecond + int64(rate)/2) / int64(rate)
}

// framesIn returns the frames at rate in hns, rounded, and at least 1.
func framesIn(hns int64, rate int) int {
	return max(int((hns*int64(rate)+hnsPerSecond/2)/hnsPerSecond), 1)
}

// bufferFor returns the buffer to ask for: as many periods as BufferFrames or Periods of
// own need, whichever is more. period is own or longer. usbaudio.sys rounds to the nearest
// whole period, so anything else could get less. The other drivers round up to a page, and
// what they grant is rarely a whole number of periods. So what a Negotiated holds is asked
// for as it is, or the buffer would grow every time a stream is reopened with it.
func (g Geometry) bufferFor(own, period int64, rate int) int64 {
	want := hnsIn(g.BufferFrames, rate)
	if g.PeriodFrames == framesIn(own, rate) && g.Periods == g.BufferFrames/g.PeriodFrames {
		return want
	}
	least := max(int64(g.Periods)*own, want)
	frames := framesIn(period, rate) // of a packet: whole ones, so a little more or less than the period
	return max((least+period-1)/period, int64((g.BufferFrames+frames-1)/frames)) * period
}

// initializeStream initializes c for f with the geometry nearest g that the endpoint
// takes, and returns its period. A refused geometry is changed step by step, so the
// search ends:
//
//   - A period the endpoint does not take at this format is doubled.
//   - A buffer size error can mean too many periods. If the caller left the period open,
//     the same buffer is tried with one so long that mostPeriods of them hold it.
//   - After that the buffer is halved until 2 periods are left, with a stop at mostPeriods
//     of the endpoint's or the caller's period, where a longer one is given up. A longer
//     one that is refused as a period is given up at once.
//   - Without the memory for the buffer it is halved as well.
//
// Every retry needs a fresh IAudioClient, because one that failed Initialize cannot be
// initialized again. The last refusal is a *GeometryError.
func initializeStream(c streamInitializer, f *waveFormatExtensible, g Geometry) (period int64, err error) {
	defPer, minPer, err := c.devicePeriods()
	if err != nil {
		return 0, err
	}
	rate := int(f.nSamplesPerSec)
	own := max(defPer, minPer)
	if g.PeriodFrames > 0 {
		own = min(max(hnsIn(g.PeriodFrames, rate), minPer, shortestPeriod), longestPeriod)
	} else if own <= 0 {
		own = fallbackPeriod
	}
	period = own
	for limit := int64(longestBuffer); ; {
		buffer := min(g.bufferFor(own, period, rate), limit)
		hr := c.initialize(f, buffer, period)
		tooLong := hr == hrBufferSizeError || hr == hrOutOfMemory
		switch {
		case !hr.failed():
			return period, nil
		case period != own && tooLong && buffer/2 > mostPeriods*own:
			limit = buffer / 2
		case period != own && (tooLong || hr == hrInvalidDevicePeriod):
			period, limit = own, mostPeriods*own
		case hr == hrInvalidDevicePeriod && own < longestPeriod:
			own = min(2*own, longestPeriod)
			period, limit = own, longestBuffer
		case hr == hrBufferSizeError && buffer > mostPeriods*own && g.PeriodFrames == 0:
			period = (buffer/mostPeriods/periodStep + 1) * periodStep
		case hr == hrBufferSizeError && buffer > mostPeriods*own:
			limit = max(buffer/2, mostPeriods*own)
		case tooLong && buffer > 2*own:
			limit = max(buffer/2, 2*own)
		default:
			err := error(&hresultError{Op: "IAudioClient::Initialize", HR: hr})
			if tooLong || hr == hrInvalidDevicePeriod {
				err = &GeometryError{Rate: rate, PeriodFrames: framesIn(period, rate), Periods: int(buffer / period), Err: err}
			}
			return 0, err
		}
		if err := c.reactivate(); err != nil {
			return 0, err
		}
	}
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
// that takes none gives a *BadFormatError with Rate 0. It holds c.mu to the end, like
// Negotiate: its caller opens a Client for the query alone.
func (c *Client) SupportedRates(channels int, sf SampleFormat) ([]int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, ErrClosed
	}
	return supportedRates(c, channels, sf)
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
	if c.closed || c.client == nil {
		return ErrClosed
	}
	r, _, _ := syscall.SyscallN(methodAddr(c.client, mClientStart), uintptr(c.client))
	if h := hresult(uint32(r)); h.failed() {
		return &hresultError{Op: "IAudioClient::Start", HR: h}
	}
	c.lastPacket = time.Now()
	return nil
}

// Read fills buf with whole interleaved frames and returns the number of frames
// read and how many were lost and not reported yet (which the caller counts as an
// xrun): before the first of them, or behind the rest of a packet that they begin
// with. It blocks until at least one frame is available. It returns ErrClosed when
// Close is called (unblocking a parked Read), an error that wraps ErrDeviceGone when
// the endpoint is invalidated, or when no frame arrives and it is no longer active,
// and one that wraps ErrStalled after stallBound without a frame. buf must be a whole
// number of frames.
func (c *Client) Read(buf []byte) (frames int, lost int64, err error) {
	frameBytes := c.neg.blockAlign()
	if frameBytes == 0 || len(buf) < frameBytes {
		return 0, 0, nil
	}
	// Read returns with the first frame, so the time without one starts here.
	var idle time.Duration
	last := time.Now()
	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return 0, 0, ErrClosed
		}
		n, lost, err := c.fill(buf)
		if n == 0 && err == nil && idle >= silenceStep {
			err = c.checkActive()
		}
		wait := pollWait(c.period, c.longestWait, last.Sub(c.lastPacket))
		if c.lastHR == sOK {
			wait = minPoll // the packet held nothing new, and the next one may wait behind it
		}
		c.mu.Unlock()
		switch {
		case err != nil:
			return 0, 0, err
		case n > 0:
			carried := (len(c.carryBuf) - c.carryOff) / frameBytes
			c.queued = c.loss.queued(time.Now(), c.neg) + int64(carried)
			return n, lost, nil
		case idle >= stallBound:
			return 0, 0, c.stallError()
		}

		if c.timer == nil {
			c.timer = time.NewTimer(wait)
		} else {
			c.timer.Reset(wait)
		}
		select {
		case <-c.timer.C:
		case <-c.closing:
			return 0, 0, ErrClosed
		}
		// A round that took longer than silenceStep was a system suspend or a paused
		// process, not a silent device, so it counts as one step.
		now := time.Now()
		idle += min(now.Sub(last), silenceStep)
		last = now
	}
}

// pollWait returns how long to wait before the next GetBuffer when the last packet
// came since ago: until an eighth of a period before the next one is due, then in
// short steps, which grow while nothing comes, up to longest. longest also bounds the
// wait after a suspend or a long time between two Reads, which since includes.
func pollWait(period, longest, since time.Duration) time.Duration {
	return min(max(period*7/8-since, since/8, minPoll), longest)
}

// checkActive returns an error that wraps ErrDeviceGone when the endpoint is no
// longer active. On a running stream call it only once GetBuffer has yielded no
// frames: a stream on an endpoint the user disabled can go on delivering. Any other
// failure of GetState says nothing either way, so the caller's bound decides. The
// caller holds c.mu.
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

// Queued estimates the captured frames that the last Read which returned any left
// behind: queued in the driver, or the rest of a packet larger than its buf. Lost ones that
// are not reported yet and lie behind what it returned are among them. It belongs to the
// goroutine that calls Read.
func (c *Client) Queued() int64 { return c.queued }

// fill copies what is left of the last packet into buf, and when that does not fill it,
// reads exactly ONE GetBuffer packet behind it. It does not block and the caller holds
// c.mu. lost is the audio missing before that packet, so before the first frame in buf or
// behind the rest of the last packet: with the rest alone, a caller that does one Read per
// tick would fall behind, and lose more. A loss that only the clock shows is reported some
// packets later (see lossClock).
//
// A packet holds one period, or on usbaudio.sys, and after an overflow on other
// drivers too, everything the driver has, up to the whole buffer. fill uses the
// packet's devicePosition as ground truth, because some drivers (notably Creative's,
// seen in event-driven mode) hand out a buffer again that was already delivered: a
// packet behind the expected position is an overlap whose already-delivered prefix
// is skipped, and a packet ahead is a gap (the device dropped frames on an overrun)
// whose length is returned as lost. This keeps delivered plus lost frames equal to the
// device's own advance on every driver. lossClock adds the losses that the position
// does not show. The DATA_DISCONTINUITY flag is not used: some drivers set it on every
// packet, and usbaudio.sys sets it when nothing is missing and not after a loss.
func (c *Client) fill(buf []byte) (frames int, lost int64, err error) {
	frameBytes := c.neg.blockAlign()
	buf = buf[:len(buf)/frameBytes*frameBytes]
	n := copy(buf, c.carryBuf[c.carryOff:])
	c.carryOff += n
	if n == len(buf) {
		return n / frameBytes, 0, nil
	}

	asked := time.Now()
	pkt, hr := c.getPacketFn()
	c.lastHR = hr
	switch {
	case hr == hrBufferEmpty:
		c.loss.noteEmpty(asked, c.neg)
		return n / frameBytes, 0, nil
	case hr == hrBufferError, hr.failed() && n > 0:
		// BUFFER_ERROR is exclusive mode's "no packet was available, wait for the
		// next pass"; Read bounds how long that can go on. Any other failure comes
		// again at the next call, after the rest of the last packet.
		return n / frameBytes, 0, nil
	case hr.failed():
		return 0, 0, &hresultError{Op: opGetBuffer, HR: hr}
	case pkt.frames == 0:
		c.releaseFn(0)
		return n / frameBytes, 0, nil
	}
	c.diag.record(pkt.devPos, pkt.frames, pkt.flags)

	end := pkt.devPos + uint64(pkt.frames)
	// A packet that begins later than the first one proves devicePosition is live and
	// (stickily) arms overlap-skipping. This is evaluated BEFORE the skip so a packet
	// that both advances and overlaps still gets its overlapping prefix skipped. Some
	// drivers report a constant position (e.g. always 0): posLive never arms, whatever
	// the length of the packets, and every packet is delivered rather than being dropped
	// as a false overlap (which would silence the stream).
	if !c.havePos {
		c.firstPos = pkt.devPos
	}
	if pkt.devPos > c.firstPos {
		c.posLive = true
	}
	skip := uint32(0)
	switch {
	case !c.posLive: // first packet, or no position to go by
	case pkt.devPos < c.nextPos: // overlap: skip frames already delivered
		skip = uint32(min(c.nextPos-pkt.devPos, uint64(pkt.frames)))
	default: // gap, if any: device dropped frames (overrun)
		lost = int64(pkt.devPos - c.nextPos)
	}
	// nextPos is a monotonic high-water mark; never let a re-presented earlier
	// packet rewind it, which would re-admit already-delivered frames as a fresh
	// region or misread the next contiguous packet as a gap.
	if !c.havePos || end > c.nextPos {
		c.nextPos = end
	}
	c.havePos = true

	if use := pkt.frames - skip; use > 0 {
		c.lastPacket = time.Now()
		lost += c.loss.notePacket(asked, c.lastPacket, int64(pkt.frames), int64(use)+lost, c.neg)
		room := buf[n:]
		pktBytes := int(use) * frameBytes
		m := min(pktBytes, len(room))
		// What does not fit is kept for the next Read. carryBuf is drained here, so
		// writing into carryBuf[:0] reuses its retained capacity instead of allocating.
		c.carryOff = 0
		if pkt.flags&bufferFlagsSilent != 0 || pkt.data == nil {
			// SILENT: packet memory is undefined; deliver zeros.
			clear(room[:m])
			c.carryBuf = slices.Grow(c.carryBuf[:0], pktBytes-m)[:pktBytes-m]
			clear(c.carryBuf)
		} else {
			data := pkt.data[int(skip)*frameBytes:][:pktBytes]
			copy(room, data[:m])
			c.carryBuf = append(c.carryBuf[:0], data[m:]...)
		}
		n += m
	}
	c.releaseFn(pkt.frames)
	return n / frameBytes, lost, nil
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

// Close stops and releases the stream. It is idempotent and wakes a waiting Read at
// once. It does not wait for that Read to return, which makes no COM call after c.closed
// is set.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	close(c.closing)
	if c.client != nil {
		_, _, _ = syscall.SyscallN(methodAddr(c.client, mClientStop), uintptr(c.client))
	}
	release(c.capture)
	release(c.client)
	release(c.device)
	c.capture, c.client, c.device = nil, nil, nil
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

// initialize makes the stream timer-driven (no stream flags): only then can the buffer
// be longer than the period. An event-driven one has two buffers of one period.
func (c *Client) initialize(f *waveFormatExtensible, buffer, period int64) hresult {
	r, _, _ := syscall.SyscallN(methodAddr(c.client, mClientInitialize),
		uintptr(c.client), uintptr(shareModeExclusive), 0,
		uintptr(uint64(buffer)), uintptr(uint64(period)), uintptr(unsafe.Pointer(f)), 0)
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
