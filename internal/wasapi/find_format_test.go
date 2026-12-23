//go:build windows && (amd64 || arm64)

package wasapi

import (
	"encoding/binary"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"
	"unsafe"
)

// fakeEndpoint answers the format search like an exclusive-mode driver: it takes
// one channel count and sample format, at its rates and in the spellings it lists.
// It fails the test when a query asks for another channel count, container or
// sample type.
type fakeEndpoint struct {
	t        *testing.T
	channels int
	sf       SampleFormat
	accepts  []layout // plainHeader for the plain form
	rates    []int
	blob     []byte  // the default format
	failAt   int     // the query (from 1) that hr answers, 0 for none
	hr       hresult // what query failAt returns
	// An endpoint that is being unplugged refuses every format from query removedAt
	// on, and state check inactiveAt is the first to find it gone (0 for never).
	removedAt, inactiveAt int
	// Once the search has slept for refusesFor, the endpoint takes its formats again,
	// and once it has slept for lostAfter, hr answers every query (0 for never).
	refusesFor, lostAfter time.Duration

	queries, reads, checks int
	slept                  time.Duration
}

// plainHeader is the layout of a WAVEFORMATEX, which has no valid bits or mask.
var plainHeader = layout{plain: true}

// spelling returns the layout a driver sees in f.
func spelling(f *waveFormatExtensible) layout {
	if f.wFormatTag == 0x1 && f.cbSize == 0 {
		return plainHeader
	}
	return layout{validBits: int(f.wValidBitsPerSample), mask: f.dwChannelMask}
}

func (e *fakeEndpoint) isFormatSupported(f *waveFormatExtensible) hresult {
	e.t.Helper()
	e.queries++
	bytes := map[SampleFormat]int{SampleS16: 2, SampleS24: 3, SampleS32: 4, SampleF32: 4}[e.sf]
	subtype := ksSubtypePCM
	if e.sf == SampleF32 {
		subtype = ksSubtypeIEEEFloat
	}
	block := e.channels * bytes
	// The default format may differ from the request.
	def := rawHeader(e.blob)
	isDefault := def != nil && *f == *def
	deviates := int(f.nChannels) != e.channels || int(f.wBitsPerSample) != 8*bytes || f.subFormat != subtype ||
		int(f.nBlockAlign) != block || int(f.nAvgBytesPerSec) != block*int(f.nSamplesPerSec)
	if deviates && !isDefault {
		e.t.Errorf("query %d deviates from %d ch %v: %+v", e.queries, e.channels, e.sf, *f)
	}
	if waveFormatExSize+uintptr(f.cbSize) > unsafe.Sizeof(*f) {
		e.t.Errorf("query %d makes the driver read past the header struct", e.queries)
	}
	if e.queries == e.failAt || e.lostAfter > 0 && e.slept >= e.lostAfter {
		return e.hr
	}
	if e.removedAt > 0 && e.queries >= e.removedAt && (e.refusesFor == 0 || e.slept < e.refusesFor) {
		return hrUnsupportedFormat
	}
	if slices.Contains(e.rates, int(f.nSamplesPerSec)) && slices.Contains(e.accepts, spelling(f)) {
		return sOK
	}
	return hrUnsupportedFormat
}

func (e *fakeEndpoint) defaultFormat() []byte {
	e.reads++
	return e.blob
}

func (e *fakeEndpoint) checkActive() error {
	e.checks++
	if e.inactiveAt > 0 && e.checks >= e.inactiveAt {
		return ErrDeviceGone
	}
	return nil
}

func (e *fakeEndpoint) settleSleep(d time.Duration) { e.slept += d }

// errUnconfirmed is the error for an answer that a refusal has put in doubt.
var errUnconfirmed = &hresultError{Op: "IsFormatSupported", HR: hrUnsupportedFormat}

// matches reports whether err is or wraps want. Typed errors are compared by value.
func matches(err, want error) bool {
	if want, ok := errors.AsType[*hresultError](want); ok {
		he, ok := errors.AsType[*hresultError](err)
		return ok && *he == *want
	}
	return errors.Is(err, want) || reflect.DeepEqual(err, want)
}

// formatBlob is the property value for a default format.
func formatBlob(channels int, sf SampleFormat, l layout) []byte {
	f := pcmFormat(48000, channels, sf, l)
	return slices.Clone(unsafe.Slice((*byte)(unsafe.Pointer(f)), unsafe.Sizeof(*f)))
}

// atRate returns a copy of blob with another rate, such as the only one of a device.
func atRate(blob []byte, rate uint32) []byte {
	blob = slices.Clone(blob)
	binary.LittleEndian.PutUint32(blob[4:], rate)
	return blob
}

func TestFindFormat(t *testing.T) {
	tests := []struct {
		name     string
		channels int
		sf       SampleFormat
		accepts  []layout
		def      layout // spelling of the default format, none when zero
		want     layout
		queries  int
		reads    int
	}{
		{"mono", 1, SampleS16, []layout{{validBits: 16, mask: 0x4}}, layout{}, layout{validBits: 16, mask: 0x4}, 1, 0},
		{"24 bits in 32", 2, SampleS32, []layout{{validBits: 24, mask: 0x3}}, layout{}, layout{validBits: 24, mask: 0x3}, 2, 0},
		{"20 bits in 32", 2, SampleS32, []layout{{validBits: 20, mask: 0x3}}, layout{}, layout{validBits: 20, mask: 0x3}, 3, 0},
		{"most bits win", 2, SampleS32, []layout{{validBits: 24, mask: 0x3}, {validBits: 32, mask: 0x3}}, layout{}, layout{validBits: 32, mask: 0x3}, 1, 0},
		{"packed 24 bits", 2, SampleS24, []layout{{validBits: 24, mask: 0x3}}, layout{}, layout{validBits: 24, mask: 0x3}, 1, 0},
		{"20 bits in packed 24", 2, SampleS24, []layout{{validBits: 20, mask: 0x3}}, layout{}, layout{validBits: 20, mask: 0x3}, 2, 0},
		{"float", 2, SampleF32, []layout{{validBits: 32, mask: 0x3}}, layout{}, layout{validBits: 32, mask: 0x3}, 1, 0},
		{"no speaker positions", 10, SampleS32, []layout{{validBits: 24}}, layout{}, layout{validBits: 24}, 3, 0},
		{"first positions", 8, SampleS32, []layout{{validBits: 24, mask: 0xFF}}, layout{}, layout{validBits: 24, mask: 0xFF}, 5, 0},
		{"quad", 4, SampleS16, []layout{{validBits: 16, mask: 0x33}}, layout{}, layout{validBits: 16, mask: 0x33}, 3, 0},
		{"5.1 with side speakers", 6, SampleS16, []layout{{validBits: 16, mask: 0x60F}}, layout{}, layout{validBits: 16, mask: 0x60F}, 3, 0},
		{"7.1 with side speakers", 8, SampleS16, []layout{{validBits: 16, mask: 0x63F}}, layout{}, layout{validBits: 16, mask: 0x63F}, 3, 0},
		{"mask of the default format", 4, SampleS16, []layout{{validBits: 16, mask: 0x107}}, layout{validBits: 16, mask: 0x107}, layout{validBits: 16, mask: 0x107}, 4, 1},
		{"valid bits of the default format", 2, SampleS32, []layout{{validBits: 18, mask: 0x3}}, layout{validBits: 18, mask: 0x3}, layout{validBits: 18, mask: 0x3}, 4, 1},
		{"plain header", 2, SampleS16, []layout{plainHeader}, layout{}, plainHeader, 2, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := &fakeEndpoint{t: t, channels: tt.channels, sf: tt.sf, accepts: tt.accepts, rates: []int{48000}}
			if tt.def != (layout{}) {
				e.blob = formatBlob(tt.channels, tt.sf, tt.def)
			}
			f, err := findFormat(e, 48000, tt.channels, tt.sf)
			if err != nil {
				t.Fatalf("findFormat: %v", err)
			}
			if got := spelling(f); got != tt.want || f.nSamplesPerSec != 48000 {
				t.Errorf("header = %+v at %d Hz, want %+v at 48000 Hz", got, f.nSamplesPerSec, tt.want)
			}
			if e.queries != tt.queries || e.reads != tt.reads {
				t.Errorf("%d queries and %d property reads, want %d and %d", e.queries, e.reads, tt.queries, tt.reads)
			}
		})
	}
}

// A default format longer than the header struct still shows its mask and valid
// bits, although it cannot be passed to the driver.
func TestFindFormatReadsLongDefaultFormat(t *testing.T) {
	want := layout{validBits: 16, mask: 0x107}
	e := &fakeEndpoint{t: t, channels: 4, sf: SampleS16, accepts: []layout{want}, rates: []int{48000},
		blob: formatBlob(4, SampleS16, want)}
	e.blob[16]++ // cbSize past the end of the struct
	f, err := findFormat(e, 48000, 4, SampleS16)
	if err != nil {
		t.Fatalf("findFormat: %v", err)
	}
	if got := spelling(f); got != want {
		t.Errorf("header = %+v, want %+v", got, want)
	}
}

func TestFindFormatTakesInvalidArgAsRefusal(t *testing.T) {
	want := layout{validBits: 24, mask: 0x3}
	e := &fakeEndpoint{t: t, channels: 2, sf: SampleS32, accepts: []layout{want}, rates: []int{48000},
		failAt: 1, hr: hrInvalidArg}
	f, err := findFormat(e, 48000, 2, SampleS32)
	if err != nil {
		t.Fatalf("findFormat: %v", err)
	}
	if got := spelling(f); got != want {
		t.Errorf("header = %+v, want %+v", got, want)
	}
}

func TestRejectsChannelsOutsideHeader(t *testing.T) {
	for _, channels := range []int{-1, 0, 65536 + 2} {
		e := &fakeEndpoint{t: t, channels: 2, sf: SampleS16, accepts: []layout{{validBits: 16}}, rates: []int{48000}}
		_, err := findFormat(e, 48000, channels, SampleS16)
		if _, ok := errors.AsType[*BadFormatError](err); !ok || e.queries != 0 {
			t.Errorf("%d channels: err = %v after %d queries, want *BadFormatError after none", channels, err, e.queries)
		}
		_, err = supportedRates(e, channels, SampleS16)
		if _, ok := errors.AsType[*BadFormatError](err); !ok || e.queries != 0 {
			t.Errorf("rates for %d channels: err = %v after %d queries, want *BadFormatError after none", channels, err, e.queries)
		}
	}
}

func TestFindFormatErrors(t *testing.T) {
	// 24 valid bits in 32, stereo, at 44.1, 48 and 96 kHz.
	endpoint := func(t *testing.T) *fakeEndpoint {
		t.Helper()
		return &fakeEndpoint{t: t, channels: 2, sf: SampleS32,
			accepts: []layout{{validBits: 24, mask: 0x3}}, rates: []int{44100, 48000, 96000}}
	}

	t.Run("refused rate", func(t *testing.T) {
		_, err := findFormat(endpoint(t), 192000, 2, SampleS32)
		bre, ok := errors.AsType[*BadRateError](err)
		if !ok || *bre != (BadRateError{Requested: 192000, Min: 44100, Max: 96000}) {
			t.Errorf("err = %v, want *BadRateError for 192000 with 44100..96000", err)
		}
	})
	t.Run("refused rate with the plain header", func(t *testing.T) {
		e := &fakeEndpoint{t: t, channels: 2, sf: SampleS16, accepts: []layout{plainHeader}, rates: []int{44100, 48000}}
		_, err := findFormat(e, 192000, 2, SampleS16)
		bre, ok := errors.AsType[*BadRateError](err)
		if !ok || *bre != (BadRateError{Requested: 192000, Min: 44100, Max: 48000}) {
			t.Errorf("err = %v, want *BadRateError for 192000 with 44100..48000", err)
		}
	})
	t.Run("refused rate on an endpoint with a rate of its own", func(t *testing.T) {
		e := endpoint(t)
		e.rates, e.blob = []int{500000}, atRate(formatBlob(2, SampleS32, e.accepts[0]), 500000)
		_, err := findFormat(e, 48000, 2, SampleS32)
		bre, ok := errors.AsType[*BadRateError](err)
		if !ok || *bre != (BadRateError{Requested: 48000, Min: 500000, Max: 500000}) {
			t.Errorf("err = %v, want *BadRateError for 48000 with 500000..500000", err)
		}
	})
	// The plain header says integer PCM, so a float request must not use it.
	t.Run("plain header for float", func(t *testing.T) {
		e := &fakeEndpoint{t: t, channels: 2, sf: SampleF32, accepts: []layout{plainHeader}, rates: []int{48000}}
		_, err := findFormat(e, 48000, 2, SampleF32)
		if _, ok := errors.AsType[*BadFormatError](err); !ok {
			t.Errorf("err = %v, want *BadFormatError", err)
		}
	})
	t.Run("refused format", func(t *testing.T) {
		e := endpoint(t)
		e.accepts = nil
		_, err := findFormat(e, 48000, 2, SampleS32)
		bfe, ok := errors.AsType[*BadFormatError](err)
		if !ok || *bfe != (BadFormatError{Rate: 48000, Channels: 2, Format: SampleS32}) {
			t.Errorf("err = %v, want *BadFormatError for 48000 Hz, 2 ch, s32", err)
		}
	})

	// At 192 kHz queries 1 to 3 are the usual layouts and the rest is the rate sweep.
	for _, tt := range []struct {
		name   string
		failAt int
	}{
		{"lost at the first query", 1},
		{"lost at the second layout", 2},
		{"lost in the rate sweep", 5},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := endpoint(t)
			e.failAt, e.hr = tt.failAt, hrDeviceInvalidated
			_, err := findFormat(e, 192000, 2, SampleS32)
			if !errors.Is(err, ErrDeviceGone) {
				t.Errorf("err = %v, want ErrDeviceGone", err)
			}
			if e.queries != tt.failAt {
				t.Errorf("%d queries, want none after query %d", e.queries, tt.failAt)
			}
		})
	}
}

// A refusal is checked against the last header the endpoint took, or against its own
// default format when it took none: an endpoint that is being unplugged refuses that
// too, for a moment before its state changes.
func TestFindFormatConfirmsRefusal(t *testing.T) {
	const ms = time.Millisecond
	badRate := &BadRateError{Requested: 192000, Min: 44100, Max: 96000}
	badFormat := &BadFormatError{Rate: 192000, Channels: 2, Format: SampleS32}
	s32 := layout{validBits: 24, mask: 0x3}
	def := formatBlob(2, SampleS32, s32)
	tooLong := slices.Clone(def)
	tooLong[16]++ // cbSize past the end of the struct

	// The search takes 18 queries before it comes to 44.1 kHz, the first rate the
	// endpoint takes, and 2 for that one.
	tests := []struct {
		name   string
		e      fakeEndpoint
		want   error
		checks int
		slept  time.Duration
	}{
		{"healthy", fakeEndpoint{blob: def}, badRate, 0, 0},
		{"refuses its default format but stays active", fakeEndpoint{blob: def, removedAt: 1}, badFormat, 21, 200 * ms},
		{"no default format", fakeEndpoint{removedAt: 1}, badFormat, 21, 200 * ms},
		{"default format longer than the struct", fakeEndpoint{blob: tooLong, removedAt: 1}, badFormat, 21, 200 * ms},
		{"unplugged before the search", fakeEndpoint{blob: def, removedAt: 1, inactiveAt: 3}, ErrDeviceGone, 3, 20 * ms},
		{"unplugged before the search, no default format", fakeEndpoint{removedAt: 1, inactiveAt: 3}, ErrDeviceGone, 3, 20 * ms},
		{"unplugged in the rate sweep, no default format", fakeEndpoint{removedAt: 21, inactiveAt: 1}, ErrDeviceGone, 1, 0},
		{"query fails once the endpoint is gone", fakeEndpoint{blob: def, removedAt: 1, lostAfter: 10 * ms}, ErrDeviceGone, 1, 10 * ms},
		{"takes its default format after a refusal", fakeEndpoint{blob: def, removedAt: 1, refusesFor: 10 * ms}, errUnconfirmed, 1, 10 * ms},
		{"takes the last header after a refusal", fakeEndpoint{blob: def, removedAt: 21, refusesFor: 10 * ms}, errUnconfirmed, 1, 10 * ms},
		{"refuses the last header but stays active", fakeEndpoint{blob: def, removedAt: 21}, errUnconfirmed, 21, 200 * ms},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := &tt.e
			e.t, e.channels, e.sf, e.hr = t, 2, SampleS32, hrDeviceInvalidated
			e.accepts, e.rates = []layout{s32}, []int{44100, 48000, 96000}
			_, err := findFormat(e, 192000, 2, SampleS32)
			if !matches(err, tt.want) {
				t.Errorf("err = %v, want %v", err, tt.want)
			}
			if e.checks != tt.checks || e.slept != tt.slept {
				t.Errorf("%d state checks and %v of sleep, want %d and %v", e.checks, e.slept, tt.checks, tt.slept)
			}
		})
	}

	// The default format of some devices is an 18-byte WAVEFORMATEX, which a driver
	// takes as it is.
	t.Run("plain default format", func(t *testing.T) {
		e := &fakeEndpoint{t: t, channels: 2, sf: SampleS32, accepts: []layout{plainHeader}, rates: []int{48000},
			blob: formatBlob(2, SampleS16, layout{validBits: 16, plain: true})[:18]}
		_, err := findFormat(e, 192000, 2, SampleS32)
		if _, ok := errors.AsType[*BadFormatError](err); !ok || e.checks != 0 {
			t.Errorf("err = %v after %d state checks, want *BadFormatError after none", err, e.checks)
		}
	})
}

// fakeOpener answers the format search and Initialize.
type fakeOpener struct {
	fakeEndpoint
	fakeInitializer
}

// Initialize gets the header the search found, the first one the endpoint takes.
func TestOpenFormat(t *testing.T) {
	want := layout{validBits: 24, mask: 0x3}
	c := &fakeOpener{
		fakeEndpoint{t: t, channels: 2, sf: SampleS32, accepts: []layout{want}, rates: []int{48000}},
		fakeInitializer{defPer: 100_000, hrs: []hresult{sOK}},
	}
	f, _, err := openFormat(c, 48000, 2, SampleS32, Geometry{Periods: 2, BufferFrames: 96000})
	if err != nil {
		t.Fatalf("openFormat: %v", err)
	}
	if len(c.headers) != 1 || spelling(&c.headers[0]) != want || *f != c.headers[0] {
		t.Errorf("headers of Initialize = %+v, returned %+v, want one with %+v", c.headers, *f, want)
	}
}

// An endpoint that is being unplugged can take a header and then fail Initialize
// before its state changes.
func TestOpenFormatConfirmsInitializeFailure(t *testing.T) {
	const errorBusy hresult = 0x800700AA // HRESULT_FROM_WIN32(ERROR_BUSY)
	tests := []struct {
		name                  string
		hr                    hresult
		removedAt, inactiveAt int
		refusesFor            time.Duration
		want                  error // nil for the Initialize error itself
		queries, checks       int
	}{
		{"unplugged, format refused", hrUnsupportedFormat, 2, 3, 0, ErrDeviceGone, 4, 3},
		{"unplugged, busy", errorBusy, 2, 3, 0, ErrDeviceGone, 4, 3},
		{"healthy", errorBusy, 0, 0, 0, nil, 2, 0},
		{"refused once more, then taken", errorBusy, 2, 0, settleStep, nil, 3, 1},
		{"classified", hrDeviceInUse, 2, 1, 0, nil, 1, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			usual := layout{validBits: 16, mask: 0x3}
			c := &fakeOpener{
				fakeEndpoint{t: t, channels: 2, sf: SampleS16, accepts: []layout{usual}, rates: []int{48000},
					removedAt: tt.removedAt, inactiveAt: tt.inactiveAt, refusesFor: tt.refusesFor},
				fakeInitializer{defPer: 100_000, hrs: []hresult{tt.hr}},
			}
			_, _, err := openFormat(c, 48000, 2, SampleS16, Geometry{Periods: 2, BufferFrames: 96000})
			if tt.want != nil {
				if !errors.Is(err, tt.want) {
					t.Errorf("err = %v, want %v", err, tt.want)
				}
			} else if he, ok := errors.AsType[*hresultError](err); !ok || he.HR != tt.hr {
				t.Errorf("err = %v, want the Initialize failure 0x%08X", err, uint32(tt.hr))
			}
			if c.queries != tt.queries || c.checks != tt.checks {
				t.Errorf("%d queries and %d state checks, want %d and %d", c.queries, c.checks, tt.queries, tt.checks)
			}
		})
	}
}

// A failed reactivation leaves no IAudioClient, so the endpoint cannot be asked.
func TestIsFormatSupportedWithoutClient(t *testing.T) {
	if hr := new(Client).isFormatSupported(new(waveFormatExtensible)); !hr.refusesFormat() {
		t.Errorf("isFormatSupported = %s, want a refusal", hr.name())
	}
}

// The default format is a user setting, so an endpoint that takes a usual layout
// must open the same whatever it is set to.
func TestDefaultFormatDoesNotDecide(t *testing.T) {
	odd := layout{validBits: 16, mask: 0x5}
	plainTag := formatBlob(2, SampleS16, odd)
	plainTag[0], plainTag[1] = 0x1, 0x0
	tests := []struct {
		name     string
		channels int
		sf       SampleFormat
		accepts  []layout
		blobs    [][]byte
		want     layout
	}{
		{"several usual layouts", 8, SampleS32,
			[]layout{{validBits: 20}, {validBits: 24, mask: 0x63F}, {validBits: 24, mask: 0xFF}},
			[][]byte{
				nil,
				formatBlob(8, SampleS32, layout{validBits: 20}),
				formatBlob(8, SampleS32, layout{validBits: 24, mask: 0x63F}),
				formatBlob(8, SampleS32, layout{validBits: 24, mask: 0xFF}),
			},
			layout{validBits: 24, mask: 0xFF}},
		// Each blob shows the mask 0x5, which the endpoint takes, but is no stereo
		// WAVEFORMATEXTENSIBLE.
		{"unusable default format", 2, SampleS16,
			[]layout{odd, plainHeader},
			[][]byte{
				nil,
				formatBlob(2, SampleS16, odd)[:39],
				plainTag,
				formatBlob(4, SampleS16, odd),
			},
			plainHeader},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for i, blob := range tt.blobs {
				e := &fakeEndpoint{t: t, channels: tt.channels, sf: tt.sf, accepts: tt.accepts, rates: []int{48000}, blob: blob}
				f, err := findFormat(e, 48000, tt.channels, tt.sf)
				if err != nil {
					t.Errorf("default format %d: %v", i, err)
					continue
				}
				if got := spelling(f); got != tt.want {
					t.Errorf("default format %d: header = %+v, want %+v", i, got, tt.want)
				}
			}
		})
	}
}

func TestSupportedRates(t *testing.T) {
	usual, odd := layout{validBits: 24, mask: 0x3}, layout{validBits: 24, mask: 0x5}
	accepts, def := []layout{usual}, formatBlob(2, SampleS32, usual)
	rates := []int{44100, 48000}
	tests := []struct {
		name    string
		sf      SampleFormat
		e       fakeEndpoint
		wantErr error
	}{
		{"24 bits in 32", SampleS32, fakeEndpoint{accepts: accepts, blob: def, rates: rates}, nil},
		{"every standard rate", SampleS32, fakeEndpoint{accepts: accepts, blob: def, rates: []int{
			8000, 11025, 16000, 22050, 32000, 44100, 48000, 64000, 88200, 96000,
			176400, 192000, 200000, 250000, 256000, 352800, 384000,
		}}, nil},
		{"default format at a rate that is not standard", SampleS32, fakeEndpoint{accepts: accepts, blob: atRate(def, 50000), rates: []int{48000, 50000, 96000}}, nil},
		// Such a device can have an 18-byte WAVEFORMATEX as its default format.
		{"plain default format at the only rate", SampleS16, fakeEndpoint{
			accepts: []layout{{validBits: 16, mask: 0x3}}, rates: []int{500000},
			blob: atRate(formatBlob(2, SampleS16, plainHeader)[:18], 500000),
		}, nil},
		{"layout of the default format", SampleS32, fakeEndpoint{accepts: []layout{odd}, blob: formatBlob(2, SampleS32, odd), rates: rates}, nil},
		{"plain header", SampleS16, fakeEndpoint{accepts: []layout{plainHeader}, rates: rates}, nil},
		{"nothing accepted", SampleS32, fakeEndpoint{blob: def}, &BadFormatError{Channels: 2, Format: SampleS32}},
		// The endpoint takes 44.1 kHz at query 17 and refuses everything after it.
		{"unplugged in the sweep", SampleS32, fakeEndpoint{accepts: accepts, blob: def, rates: rates, removedAt: 18, inactiveAt: 2}, ErrDeviceGone},
		{"unplugged in the sweep, no default format", SampleS32, fakeEndpoint{accepts: accepts, rates: rates, removedAt: 18, inactiveAt: 1}, ErrDeviceGone},
		{"unplugged before the sweep", SampleS32, fakeEndpoint{accepts: accepts, blob: def, rates: rates, removedAt: 1, inactiveAt: 2}, ErrDeviceGone},
		{"refuses what it took, but stays active", SampleS32, fakeEndpoint{accepts: accepts, blob: def, rates: rates, removedAt: 18}, errUnconfirmed},
		{"takes it again after a refusal", SampleS32, fakeEndpoint{accepts: accepts, blob: def, rates: rates, removedAt: 18, refusesFor: settleStep}, errUnconfirmed},
		{"exclusive access disabled", SampleS32, fakeEndpoint{failAt: 1, hr: hrExclusiveNotAllowed}, ErrExclusiveNotAllowed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := &tt.e
			e.t, e.channels, e.sf = t, 2, tt.sf
			got, err := supportedRates(e, 2, tt.sf)
			if !matches(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if err == nil && !slices.Equal(got, e.rates) {
				t.Errorf("rates = %v, want %v", got, e.rates)
			}
			if err != nil && got != nil {
				t.Errorf("rates = %v with an error, want none", got)
			}
		})
	}
}

// A closed Client has released the COM objects that a query and Negotiate need.
func TestSupportedRatesAfterClose(t *testing.T) {
	c := &Client{closing: make(chan struct{})}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if rates, err := c.SupportedRates(2, SampleS16); rates != nil || !errors.Is(err, ErrClosed) {
		t.Errorf("SupportedRates = %v, %v, want ErrClosed", rates, err)
	}
	if _, err := c.Negotiate(48000, 2, SampleS16, Geometry{}); !errors.Is(err, ErrClosed) {
		t.Errorf("Negotiate = %v, want ErrClosed", err)
	}
}

// queryRates and negotiate are the calls that search for a format.
func queryRates(c *Client) error { _, err := c.SupportedRates(2, SampleS16); return err }
func negotiate(c *Client) error  { _, err := c.Negotiate(48000, 2, SampleS16, Geometry{}); return err }

// parkSearch starts call on the default endpoint and holds it where it asks for the
// endpoint state, until resume is called. The call reads the default format first, which
// takes a real endpoint, so the test skips where there is none, as on GitHub's Windows
// runners.
func parkSearch(t *testing.T, call func(c *Client) error) (c *Client, resume func(), result <-chan error) {
	t.Helper()
	c, err := Open("")
	if err != nil {
		t.Skipf("no capture endpoint: %v", err)
	}
	// Without an IAudioClient every format is refused, so the state is asked for.
	release(c.client)
	c.client = nil
	asked, answer, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	c.stateFn = func() (uint32, error) {
		close(asked)
		<-answer
		return 0x4, nil // DEVICE_STATE_NOTPRESENT, which ends the search
	}
	go func() { done <- call(c) }()
	select {
	case <-asked:
	case err := <-done:
		_ = c.Close()
		t.Fatalf("returned %v without asking for the endpoint state", err)
	}
	return c, func() { close(answer) }, done
}

// closeAsync closes c in another goroutine. The channel is closed once Close returns.
func closeAsync(c *Client) <-chan struct{} {
	closed := make(chan struct{})
	go func() {
		_ = c.Close()
		close(closed)
	}()
	return closed
}

// The search uses the COM objects that Close releases.
func TestCloseWaitsForFormatSearch(t *testing.T) {
	for name, call := range map[string]func(*Client) error{"SupportedRates": queryRates, "Negotiate": negotiate} {
		t.Run(name, func(t *testing.T) {
			c, resume, result := parkSearch(t, call)
			closed := closeAsync(c)
			select {
			case <-closed:
				t.Error("Close did not wait for the call")
			case <-time.After(50 * time.Millisecond):
			}
			resume()
			if err := <-result; err == nil {
				t.Error("the call succeeded without an IAudioClient")
			}
			<-closed
		})
	}
}

// A Read needs c.mu, so a rate query leaves it free, and a Close that gets it decides
// the result of the query.
func TestSupportedRatesYieldsToReadAndClose(t *testing.T) {
	c, resume, result := parkSearch(t, queryRates)
	if !c.mu.TryLock() {
		resume()
		t.Fatal("the query holds c.mu")
	}
	c.mu.Unlock()
	closed := closeAsync(c)
	for !c.closed.Load() {
		time.Sleep(time.Millisecond)
	}
	resume()
	if err := <-result; !errors.Is(err, ErrClosed) {
		t.Errorf("SupportedRates = %v, want ErrClosed", err)
	}
	<-closed
}
