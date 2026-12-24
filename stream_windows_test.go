//go:build windows && (amd64 || arm64)

package capture

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tphakala/go-audio-capture/internal/wasapi"
)

// errUnclassifiedProbe stands in for an internal error that translateWASAPIError
// does not classify, to assert the default branch passes it through unchanged.
var errUnclassifiedProbe = errors.New("wasapi: unclassified probe error")

// fakeDevice implements the wasapiDevice seam so Open/Read/Close are testable
// with no audio hardware, mirroring fakePCM on the Linux side.
type fakeDevice struct {
	queued   int64
	neg      wasapi.Negotiated
	asked    wasapi.Geometry // what Negotiate was asked for
	negErr   error
	readFn   func() (int, int64, error)
	block    chan struct{} // closed by Close to unblock a parked Read
	parked   chan struct{} // closed by readFn once it is about to park, if non-nil
	started  bool
	startErr error // when set, Start returns it
}

func (f *fakeDevice) Negotiate(rate, channels int, sf wasapi.SampleFormat, g wasapi.Geometry) (wasapi.Negotiated, error) {
	f.asked = g
	if f.negErr != nil {
		return wasapi.Negotiated{}, f.negErr
	}
	n := f.neg
	if n.Rate == 0 {
		n = wasapi.Negotiated{Rate: rate, Channels: channels, Bits: sf.Bits(), PeriodFrames: 480, Periods: 200, BufferFrames: 96256}
	}
	return n, nil
}
func (f *fakeDevice) Start() error { f.started = true; return f.startErr }
func (f *fakeDevice) Read(_ []byte) (frames int, lost int64, err error) {
	return f.readFn()
}
func (f *fakeDevice) Queued() int64 { return f.queued }
func (f *fakeDevice) Close() error {
	if f.block != nil {
		close(f.block)
	}
	return nil
}

func swapOpenEndpoint(d wasapiDevice) func() {
	prev := openEndpoint
	openEndpoint = func(_ string) (wasapiDevice, error) { return d, nil }
	return func() { openEndpoint = prev }
}

func TestOpenReportsNegotiated(t *testing.T) {
	defer swapOpenEndpoint(&fakeDevice{neg: wasapi.Negotiated{
		Rate: 48000, Channels: 2, Bits: 32, ValidBits: 24, PeriodFrames: 480, Periods: 200, BufferFrames: 96256,
	}})()
	s, err := Open(Config{Device: "default", Rate: 48000, Channels: 2, Format: FormatS32LE})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	got := s.Negotiated()
	if got.Rate != 48000 || got.Channels != 2 || got.PeriodFrames != 480 || got.Periods != 200 || got.BufferFrames != 96256 {
		t.Errorf("Negotiated = %+v, want rate 48000, ch 2, period 480, periods 200, buffer 96256", got)
	}
	if got.Format != FormatS32LE || got.ValidBits != 24 {
		t.Errorf("Negotiated = %v with %d valid bits, want s32 with 24", got.Format, got.ValidBits)
	}
}

// TestReadCountsLoss checks that Xruns and LostFrames add up what the device returned, and
// that QueuedFrames is what it said last.
func TestReadCountsLoss(t *testing.T) {
	reads := []struct {
		lost, queued int64  // what the device says
		xruns, total uint64 // what the stream has to report then
	}{{960, 240, 1, 960}, {0, 100, 1, 960}, {40, 0, 2, 1000}, {0, 30, 2, 1000}}
	calls := 0
	f := &fakeDevice{}
	f.readFn = func() (int, int64, error) {
		calls++
		f.queued = reads[calls-1].queued
		return 480, reads[calls-1].lost, nil
	}
	defer swapOpenEndpoint(f)()
	s, err := Open(Config{Device: "", Rate: 48000, Channels: 1, Format: FormatS16LE})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	for i, want := range reads {
		if n, err := s.Read(make([]byte, 480*2)); err != nil || n != 480 {
			t.Fatalf("Read %d = %d, %v; want 480, nil", i, n, err)
		}
		if s.Xruns() != want.xruns || s.LostFrames() != want.total || s.QueuedFrames() != int(want.queued) {
			t.Errorf("after Read %d: Xruns %d, LostFrames %d, QueuedFrames %d, want %d, %d, %d",
				i, s.Xruns(), s.LostFrames(), s.QueuedFrames(), want.xruns, want.total, want.queued)
		}
	}
}

func TestCloseUnblocksRead(t *testing.T) {
	f := &fakeDevice{block: make(chan struct{}), parked: make(chan struct{})}
	f.readFn = func() (int, int64, error) {
		close(f.parked) // signal that Read has reached the park
		<-f.block       // park until Close unblocks us
		return 0, 0, wasapi.ErrClosed
	}
	defer swapOpenEndpoint(f)()
	s, err := Open(Config{Device: "", Rate: 48000, Channels: 1, Format: FormatS16LE})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	done := make(chan error, 1)
	go func() { _, e := s.Read(make([]byte, 96)); done <- e }()
	<-f.parked // deterministically wait until Read has parked, no timing guess
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case e := <-done:
		if !errors.Is(e, ErrClosed) {
			t.Fatalf("Read after Close = %v, want ErrClosed", e)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Read did not return after Close")
	}
}

func TestReadAfterCloseReturnsErrClosed(t *testing.T) {
	defer swapOpenEndpoint(&fakeDevice{readFn: func() (int, int64, error) { return 0, 0, nil }})()
	s, err := Open(Config{Device: "", Rate: 48000, Channels: 1, Format: FormatS16LE})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := s.Read(make([]byte, 96)); !errors.Is(err, ErrClosed) {
		t.Errorf("Read after Close = %v, want ErrClosed", err)
	}
}

func TestWaFormat(t *testing.T) {
	tests := []struct {
		f       Format
		want    wasapi.SampleFormat
		wantErr bool
	}{
		{FormatS16LE, wasapi.SampleS16, false},
		{FormatS32LE, wasapi.SampleS32, false},
		{FormatF32LE, wasapi.SampleF32, false},
		{FormatS243LE, wasapi.SampleS24, false},
		{Format(99), 0, true},
	}
	for _, tt := range tests {
		got, err := waFormat(tt.f)
		if tt.wantErr {
			if err == nil {
				t.Errorf("waFormat(%v) err = nil, want error", tt.f)
			}
			continue
		}
		if err != nil || got != tt.want {
			t.Errorf("waFormat(%v) = (%v, %v), want (%v, nil)", tt.f, got, err, tt.want)
		}
	}
}

func TestOpenRejectsS24LE(t *testing.T) {
	prev := openEndpoint
	t.Cleanup(func() { openEndpoint = prev })
	openEndpoint = func(string) (wasapiDevice, error) {
		t.Fatal("must not open an endpoint for a format WASAPI does not have")
		return nil, errors.New("unreachable")
	}
	_, err := Open(Config{Rate: 48000, Channels: 2, Format: FormatS24LE})
	ce, ok := errors.AsType[*ConfigError](err)
	if !ok || ce.Field != fieldFormat {
		t.Fatalf("err = %v, want *ConfigError for field format", err)
	}
	if !strings.Contains(ce.Reason, "use s32") || !strings.Contains(ce.Reason, "or s24_3le (packed)") {
		t.Errorf("reason = %q, want it to name s32 and s24_3le as the formats to use", ce.Reason)
	}
}

func TestOpenRejectsBadConfig(t *testing.T) {
	defer swapOpenEndpoint(&fakeDevice{readFn: func() (int, int64, error) { return 0, 0, nil }})()
	tests := []Config{
		{Device: "", Rate: 0, Channels: 1, Format: FormatS16LE},
		{Device: "", Rate: 48000, Channels: 0, Format: FormatS16LE},
		{Device: "", Rate: 48000, Channels: 1, Format: Format(99)},
	}
	for _, cfg := range tests {
		if _, err := Open(cfg); err == nil {
			t.Errorf("Open(%+v) = nil error, want failure", cfg)
		}
	}
}

// TestStartTranslatesErrors covers issue #10 on Windows: Start must route its
// error through the same classification as Open and Read, so an invalidated
// endpoint becomes ErrDeviceGone and a concurrent-close signal becomes
// ErrClosed, rather than leaking the raw internal/wasapi error.
func TestStartTranslatesErrors(t *testing.T) {
	tests := []struct {
		name     string
		startErr error
		check    func(error) bool
	}{
		{
			"device gone",
			wasapi.ErrDeviceGone,
			func(e error) bool { return errors.Is(e, ErrDeviceGone) },
		},
		{
			"closed",
			wasapi.ErrClosed,
			func(e error) bool { return errors.Is(e, ErrClosed) },
		},
		{
			"unclassified error passes through",
			errUnclassifiedProbe,
			func(e error) bool { return errors.Is(e, errUnclassifiedProbe) },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer swapOpenEndpoint(&fakeDevice{startErr: tt.startErr})()
			s, err := Open(Config{Device: "", Rate: 48000, Channels: 1, Format: FormatS16LE})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer func() {
				if err := s.Close(); err != nil {
					t.Errorf("Close: %v", err)
				}
			}()
			if err := s.Start(); err == nil || !tt.check(err) {
				t.Errorf("Start with %v = %v, want translated public error", tt.startErr, err)
			}
		})
	}
}

func TestOpenTranslatesNegotiateErrors(t *testing.T) {
	tests := []struct {
		name   string
		negErr error
		check  func(error) bool
	}{
		{
			"bad rate",
			&wasapi.BadRateError{Requested: 256000, Min: 44100, Max: 96000},
			func(e error) bool {
				b, ok := errors.AsType[*BadRateError](e)
				return ok && b.Requested == 256000 && b.Min == 44100 && b.Max == 96000
			},
		},
		{
			"bad format",
			&wasapi.BadFormatError{Rate: 48000, Channels: 1, Format: wasapi.SampleS16},
			func(e error) bool {
				b, ok := errors.AsType[*BadFormatError](e)
				return ok && b.Rate == 48000 && b.Channels == 1 && b.Format == FormatS16LE
			},
		},
		{
			"geometry refused",
			&wasapi.GeometryError{Rate: 48000, PeriodFrames: 480, Periods: 2, Err: errUnclassifiedProbe},
			func(e error) bool {
				g, ok := errors.AsType[*GeometryError](e)
				return ok && *g == GeometryError{Rate: 48000, PeriodFrames: 480, Periods: 2, Err: errUnclassifiedProbe}
			},
		},
		{
			"exclusive not allowed",
			wasapi.ErrExclusiveNotAllowed,
			func(e error) bool { return errors.Is(e, ErrExclusiveNotAllowed) },
		},
		{
			"access denied",
			wasapi.ErrAccessDenied,
			func(e error) bool { // the cause stays, so the text names the COM call
				return errors.Is(e, ErrAccessDenied) && errors.Is(e, wasapi.ErrAccessDenied)
			},
		},
		{
			"device in use",
			wasapi.ErrDeviceInUse,
			func(e error) bool { return errors.Is(e, ErrDeviceInUse) },
		},
		{
			"device gone",
			wasapi.ErrDeviceGone,
			func(e error) bool { return errors.Is(e, ErrDeviceGone) },
		},
		{
			"unclassified error passes through",
			errUnclassifiedProbe,
			func(e error) bool { return errors.Is(e, errUnclassifiedProbe) },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer swapOpenEndpoint(&fakeDevice{negErr: tt.negErr})()
			_, err := Open(Config{Device: "", Rate: 48000, Channels: 1, Format: FormatS16LE})
			if err == nil || !tt.check(err) {
				t.Errorf("Open with %v = %v, want translated public error", tt.negErr, err)
			}
		})
	}
}

// An endpoint that cannot be opened gives a public error as well.
func TestOpenTranslatesEndpointErrors(t *testing.T) {
	prev := openEndpoint
	t.Cleanup(func() { openEndpoint = prev })
	reason := errors.New("it names a playback endpoint")
	for _, tt := range []struct{ err, want error }{
		{&wasapi.BadIDError{ID: "id", Err: reason}, &BadDeviceError{Value: "id", Err: reason}},
		{wasapi.ErrDeviceGone, ErrDeviceGone},
	} {
		openEndpoint = func(string) (wasapiDevice, error) { return nil, tt.err }
		_, err := Open(Config{Device: "id", Rate: 48000, Channels: 1, Format: FormatS16LE})
		if !errors.Is(err, tt.want) && !reflect.DeepEqual(err, tt.want) {
			t.Errorf("Open with %v = %v, want %v", tt.err, err, tt.want)
		}
	}
}

// TestReadReportsStall pins the public form of a stall on Windows: a *StallError
// that keeps the cause and does not talk about Linux ioctls.
func TestReadReportsStall(t *testing.T) {
	cause := fmt.Errorf("%w: GetBuffer failed", wasapi.ErrStalled)
	defer swapOpenEndpoint(&fakeDevice{readFn: func() (int, int64, error) { return 0, 0, cause }})()
	s, err := Open(Config{Rate: 48000, Channels: 1, Format: FormatS16LE})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	_, err = s.Read(make([]byte, 96))
	se, ok := errors.AsType[*StallError](err)
	if !ok || se.Recoveries != 0 || !errors.Is(err, ErrDeviceStalled) || !errors.Is(err, cause) {
		t.Fatalf("Read = %v, want a *StallError that wraps the cause", err)
	}
	if want := "capture: device stalled: " + cause.Error(); err.Error() != want {
		t.Errorf("Error() = %q, want %q", err.Error(), want)
	}
}

// TestOpenAcceptsLargestFormatHeader pins the other side of the bounds: the largest
// values that fit the format header are left to the endpoint to judge.
func TestOpenAcceptsLargestFormatHeader(t *testing.T) {
	defer swapOpenEndpoint(&fakeDevice{})()
	s, err := Open(Config{Rate: 65538, Channels: 32767, Format: FormatS16LE})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_ = s.Close()
}

func TestOpenAsksForGeometry(t *testing.T) {
	for _, tt := range []struct {
		name string
		cfg  Config
		want wasapi.Geometry
	}{
		{"default", Config{}, wasapi.Geometry{Periods: 2, BufferFrames: 96000}},
		{"own values", Config{PeriodFrames: 960, Periods: 5, BufferFrames: 24000}, wasapi.Geometry{PeriodFrames: 960, Periods: 5, BufferFrames: 24000}},
		{"period count alone", Config{Periods: 5}, wasapi.Geometry{Periods: 5, BufferFrames: 960}},
		{"below the floor", Config{Periods: 1, BufferFrames: 1}, wasapi.Geometry{Periods: 2, BufferFrames: 960}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeDevice{}
			defer swapOpenEndpoint(f)()
			tt.cfg.Rate, tt.cfg.Channels, tt.cfg.Format = 48000, 2, FormatS16LE
			s, err := Open(tt.cfg)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer func() { _ = s.Close() }()
			if f.asked != tt.want {
				t.Errorf("Negotiate got %+v, want %+v", f.asked, tt.want)
			}
		})
	}
}

// TestCaptureFromDefaultEndpoint opens a real one, because nothing else shows that
// Initialize and Start agree about the mode of the stream, or that a Config reaches
// Initialize. It skips where there is none that takes the format, as on GitHub's Windows
// runners.
func TestCaptureFromDefaultEndpoint(t *testing.T) {
	const second = 48000
	open := func(c Config) (Negotiated, error) {
		s, err := Open(c)
		if err != nil {
			return Negotiated{}, err
		}
		defer func() {
			if err := s.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		}()
		n := s.Negotiated()
		if err := s.Start(); err != nil {
			t.Fatalf("Start with %+v: %v", n, err)
		}
		buf := make([]byte, 4*n.PeriodFrames)
		for got := 0; got < 3*n.PeriodFrames; {
			frames, err := s.Read(buf)
			if err != nil {
				t.Fatalf("Read with %+v: %v", n, err)
			}
			got += frames
		}
		return n, nil
	}
	cfg := Config{Rate: second, Channels: 2, Format: FormatS16LE}
	long, err := open(cfg)
	_, badFormat := errors.AsType[*BadFormatError](err)
	_, badRate := errors.AsType[*BadRateError](err)
	if badFormat || badRate || errors.Is(err, ErrDeviceGone) || errors.Is(err, ErrDeviceInUse) ||
		errors.Is(err, ErrExclusiveNotAllowed) || errors.Is(err, ErrAccessDenied) {
		t.Skipf("no endpoint to capture from: %v", err)
	}
	cfg.BufferFrames = second / 4
	short, err2 := open(cfg)
	again, err3 := open(short.Config)
	if err := errors.Join(err, err2, err3); err != nil {
		t.Fatal(err)
	}
	if short.BufferFrames >= second/2 || long.BufferFrames < short.BufferFrames {
		t.Errorf("granted %d frames of buffer for %d and %d by default", short.BufferFrames, cfg.BufferFrames, long.BufferFrames)
	}
	if again != short {
		t.Errorf("the Config of %+v was granted %+v", short, again)
	}
	t.Logf("default %+v, short %+v", long, short)
}

func TestOpenDevicePassesEndpointID(t *testing.T) {
	prev := openEndpoint
	t.Cleanup(func() { openEndpoint = prev })
	var got string
	openEndpoint = func(id string) (wasapiDevice, error) {
		got = id
		return &fakeDevice{}, nil
	}
	d := DeviceInfo{ID: "{0.0.1.00000000}.{abc}"}
	s, err := OpenDevice(d, Config{Device: "ignored", Rate: 48000, Channels: 2, Format: FormatS16LE})
	if err != nil {
		t.Fatalf("OpenDevice: %v", err)
	}
	defer func() { _ = s.Close() }()
	if got != d.ID {
		t.Errorf("opened endpoint %q, want %q", got, d.ID)
	}
	if dev := s.Negotiated().Device; dev != d.ID {
		t.Errorf("Negotiated().Device = %q, want %q", dev, d.ID)
	}
}

func TestOpenDeviceRejectsEmptyID(t *testing.T) {
	prev := openEndpoint
	t.Cleanup(func() { openEndpoint = prev })
	openEndpoint = func(string) (wasapiDevice, error) {
		t.Fatal("must not open an endpoint for an empty DeviceInfo.ID")
		return nil, errors.New("unreachable")
	}
	_, err := OpenDevice(DeviceInfo{}, Config{Rate: 48000, Channels: 2, Format: FormatS16LE})
	ce, ok := errors.AsType[*ConfigError](err)
	if !ok || ce.Field != "device" {
		t.Fatalf("err = %v, want *ConfigError for field device", err)
	}
}

func TestOpenDeviceChecksConfigBeforeDevice(t *testing.T) {
	const rate, channels = "rate", "channels"
	for _, tt := range []struct {
		name  string
		cfg   Config
		field string
	}{
		{rate, Config{Rate: 0, Channels: 1, Format: FormatS16LE}, rate},
		{channels, Config{Rate: 48000, Channels: 0, Format: FormatS16LE}, channels},
		{"format", Config{Rate: 48000, Channels: 1, Format: Format(99)}, "format"},
		{"s16 frame above 65535 bytes", Config{Rate: 48000, Channels: 32768, Format: FormatS16LE}, channels},
		{"s32 frame above 65535 bytes", Config{Rate: 48000, Channels: 16384, Format: FormatS32LE}, channels},
		{"above 4294967295 bytes per second", Config{Rate: 65539, Channels: 32767, Format: FormatS16LE}, rate},
		{"negative period", Config{Rate: 48000, Channels: 1, Format: FormatS16LE, PeriodFrames: -1}, "periodFrames"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := OpenDevice(DeviceInfo{}, tt.cfg)
			ce, ok := errors.AsType[*ConfigError](err)
			if !ok || ce.Field != tt.field {
				t.Fatalf("err = %v, want *ConfigError for field %s", err, tt.field)
			}
		})
	}
}
