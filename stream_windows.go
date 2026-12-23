//go:build windows && (amd64 || arm64)

package capture

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"sync/atomic"

	"github.com/tphakala/go-audio-capture/internal/wasapi"
)

// wasapiDevice is the WASAPI seam that Stream drives; *wasapi.Client satisfies
// it, and tests inject a fake. openEndpoint is a package var so tests can
// substitute a hardware-free implementation. It mirrors the Linux pcm seam.
type wasapiDevice interface {
	Negotiate(rate, channels int, sf wasapi.SampleFormat, g wasapi.Geometry) (wasapi.Negotiated, error)
	Start() error
	Read(buf []byte) (frames int, discontinuity bool, err error)
	Close() error
}

var openEndpoint = func(id string) (wasapiDevice, error) {
	return wasapi.Open(id)
}

// Stream is an open capture stream. Read is single-consumer; Close may be
// called from another goroutine to unblock a parked Read.
type Stream struct {
	dev        wasapiDevice
	cfg        Config
	validBits  int
	frameBytes int
	xruns      atomic.Uint64
	closed     atomic.Bool
}

// Open configures and opens an exclusive-mode capture stream. Config.Device is a
// WASAPI endpoint-id string, or "" / "default" for the default capture endpoint.
// The exact requested rate, channel count, and format are negotiated or Open
// fails with a typed error (*ConfigError, *BadDeviceError, *BadRateError,
// *BadFormatError, *GeometryError, ErrExclusiveNotAllowed, ErrAccessDenied,
// ErrDeviceInUse or ErrDeviceGone). Any other failure is returned as it is. The period
// and the buffer are targets, as on Linux: by default the endpoint's own period and a
// 2 s buffer, the longest that WASAPI allows. A period that the endpoint refuses is
// doubled, up to 1 s. When it refuses the buffer, a longer period is tried, unless
// PeriodFrames is set, because some drivers limit the number of periods (USB Audio 1.0:
// 40 ms for 2 s), and then a shorter buffer. Negotiated reports the result. The returned
// stream is prepared but not started; call Start before Read.
func Open(cfg Config) (*Stream, error) {
	sf, err := validateStreamConfig(cfg)
	if err != nil {
		return nil, err
	}
	return openOn(cfg, sf)
}

// OpenDevice opens the endpoint a DeviceInfo from Devices or Resolve names. On
// Windows Open already resolves the endpoint id directly, without enumerating,
// so this is Open with Config.Device set to d.ID; it exists so code written
// for Linux, where it usually skips an enumeration, can open what Resolve
// returned on both platforms. Config.Device is ignored and Negotiated reports
// d.ID as the device.
// An empty d.ID is a *ConfigError (field "device") rather than the default
// endpoint, because Resolve returns the concrete endpoint id; use Open with ""
// or "default" for the default endpoint.
//
//nolint:gocritic // hugeParam: OpenDevice runs once per stream, and a value parameter has no nil case and takes a Resolve result or a map element directly.
func OpenDevice(d DeviceInfo, cfg Config) (*Stream, error) {
	sf, err := validateStreamConfig(cfg)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(d.ID) == "" {
		return nil, &ConfigError{Field: "device", Reason: "DeviceInfo.ID is empty; pass a DeviceInfo from Devices or Resolve"}
	}
	cfg.Device = d.ID
	return openOn(cfg, sf)
}

// validateStreamConfig runs the endpoint-independent checks shared by Open and
// OpenDevice: rate, channels, format, then the period and buffer fields. The upper
// bound of the rate depends on the format: a second of audio has to fit the 32-bit
// nAvgBytesPerSec of the format header.
func validateStreamConfig(cfg Config) (wasapi.SampleFormat, error) {
	if cfg.Rate <= 0 {
		return 0, &ConfigError{Field: "rate", Reason: "must be positive"}
	}
	sf, err := validateLayout(cfg.Channels, cfg.Format)
	if err != nil {
		return 0, err
	}
	if err := checkMax("rate", cfg.Rate, math.MaxUint32/(cfg.Channels*cfg.Format.BytesPerSample())); err != nil {
		return 0, err
	}
	return sf, cfg.checkGeometry()
}

// validateLayout runs the checks that need no rate, which the rate queries share
// with Open: a frame has to fit the 16-bit nBlockAlign of the format header.
func validateLayout(channels int, format Format) (wasapi.SampleFormat, error) {
	if channels < 1 {
		return 0, &ConfigError{Field: "channels", Reason: "must be at least 1"}
	}
	sf, err := waFormat(format)
	if err != nil {
		return 0, err
	}
	if err := checkMax("channels", channels, math.MaxUint16/format.BytesPerSample()); err != nil {
		return 0, err
	}
	return sf, nil
}

// openOn opens the endpoint named by cfg.Device and negotiates cfg on it.
func openOn(cfg Config, sf wasapi.SampleFormat) (*Stream, error) {
	dev, err := openEndpoint(cfg.Device)
	if err != nil {
		return nil, translateWASAPIError(err, cfg.Format)
	}
	n, err := dev.Negotiate(cfg.Rate, cfg.Channels, sf, wasapi.Geometry{
		PeriodFrames: cfg.PeriodFrames,
		Periods:      max(cfg.Periods, minPeriods),
		BufferFrames: cfg.minBuffer(),
	})
	if err != nil {
		_ = dev.Close()
		return nil, translateWASAPIError(err, cfg.Format)
	}
	return &Stream{
		dev: dev,
		cfg: Config{
			Device:       cfg.Device,
			Rate:         n.Rate,
			Channels:     n.Channels,
			Format:       cfg.Format,
			PeriodFrames: n.PeriodFrames,
			Periods:      n.Periods,
			BufferFrames: n.BufferFrames,
		},
		validBits:  n.ValidBits,
		frameBytes: cfg.Channels * cfg.Format.BytesPerSample(),
	}, nil
}

// Negotiated returns the configuration the endpoint accepted, with the actual
// period and buffer size and the valid bits filled in.
func (s *Stream) Negotiated() Negotiated {
	return Negotiated{Config: s.cfg, ValidBits: s.validBits}
}

// Start begins capture. Call it once before the first Read.
func (s *Stream) Start() error {
	if s.closed.Load() {
		return ErrClosed
	}
	if err := s.dev.Start(); err != nil {
		// A concurrent Close surfaces as ErrClosed; an invalidated endpoint maps
		// to ErrDeviceGone, mirroring Open and Read so a caller classifies a lost
		// device the same way across the whole lifecycle.
		if s.closed.Load() || errors.Is(err, wasapi.ErrClosed) {
			return ErrClosed
		}
		return translateWASAPIError(err, s.cfg.Format)
	}
	return nil
}

// Read fills buf with whole interleaved frames and returns the number of frames
// read. It blocks until at least one frame is available. A gap in the device
// position is counted as an xrun (Xruns is bumped) but is not an error; on a driver
// whose position does not move, the DATA_DISCONTINUITY flag counts instead. Read
// returns ErrClosed when the stream is closed, ErrDeviceGone when the endpoint is
// invalidated, or when no frame arrives and it is no longer active, and a
// *StallError after about 5 s without a frame, which includes a Read on a stream
// that was never started. Any other device error is returned as-is.
func (s *Stream) Read(buf []byte) (int, error) {
	if s.closed.Load() {
		return 0, ErrClosed
	}
	if len(buf)/s.frameBytes == 0 {
		return 0, nil
	}
	n, discontinuity, err := s.dev.Read(buf)
	if err != nil {
		if s.closed.Load() || errors.Is(err, wasapi.ErrClosed) {
			return 0, ErrClosed
		}
		return 0, translateWASAPIError(err, s.cfg.Format)
	}
	if discontinuity {
		s.xruns.Add(1)
	}
	return n, nil
}

// Xruns returns the number of capture discontinuities seen so far. LostFrames
// does not give their length on Windows.
func (s *Stream) Xruns() uint64 { return s.xruns.Load() }

// LostFrames always returns 0 on Windows: this backend counts discontinuities in
// Xruns but does not measure yet how much audio they lost.
func (s *Stream) LostFrames() uint64 { return 0 }

// QueuedFrames always returns 0 on Windows: this backend does not estimate yet how
// much captured audio a Read leaves in the buffer.
func (s *Stream) QueuedFrames() int { return 0 }

// Close stops and closes the stream. It is idempotent and unblocks a Read
// currently parked in the driver.
func (s *Stream) Close() error {
	if s.closed.Swap(true) {
		return nil
	}
	return s.dev.Close()
}

// waFormat maps the public Format to a WASAPI sample format.
func waFormat(f Format) (wasapi.SampleFormat, error) {
	switch f {
	case FormatS16LE:
		return wasapi.SampleS16, nil
	case FormatS32LE:
		return wasapi.SampleS32, nil
	case FormatF32LE:
		return wasapi.SampleF32, nil
	case FormatS243LE:
		return wasapi.SampleS24, nil
	case FormatS24LE:
		// WASAPI puts 24 valid bits at the top of a 32-bit container and S24_LE has
		// them at the bottom, so delivering S24_LE would take a conversion.
		return 0, &ConfigError{Field: fieldFormat, Reason: "s24_le does not exist in WASAPI, which left-aligns 24-bit samples; use s32 (24 bits in 32) or s24_3le (packed)"}
	default:
		return 0, &ConfigError{Field: fieldFormat, Reason: "must be s16, s24_3le, s32, or f32"}
	}
}

// translateWASAPIError converts internal/wasapi errors into the public error
// types so callers never import internal/wasapi. format is the requested one, for
// BadFormatError. The sentinels and StallError wrap err, so the text keeps the COM
// call and the HRESULT that err names.
func translateWASAPIError(err error, format Format) error {
	if bre, ok := errors.AsType[*wasapi.BadRateError](err); ok {
		return &BadRateError{Requested: bre.Requested, Min: bre.Min, Max: bre.Max}
	}
	if bfe, ok := errors.AsType[*wasapi.BadFormatError](err); ok {
		return &BadFormatError{Rate: bfe.Rate, Channels: bfe.Channels, Format: format}
	}
	if ge, ok := errors.AsType[*wasapi.GeometryError](err); ok {
		return &GeometryError{Rate: ge.Rate, PeriodFrames: ge.PeriodFrames, Periods: ge.Periods, Err: ge.Err}
	}
	if be, ok := errors.AsType[*wasapi.BadIDError](err); ok {
		return &BadDeviceError{Value: be.ID, Err: be.Err}
	}
	if errors.Is(err, wasapi.ErrStalled) {
		return &StallError{Err: err}
	}
	for _, m := range [...]struct{ internal, public error }{
		{wasapi.ErrExclusiveNotAllowed, ErrExclusiveNotAllowed},
		{wasapi.ErrAccessDenied, ErrAccessDenied},
		{wasapi.ErrDeviceInUse, ErrDeviceInUse},
		{wasapi.ErrDeviceGone, ErrDeviceGone},
	} {
		if errors.Is(err, m.internal) {
			return fmt.Errorf("%w: %w", m.public, err)
		}
	}
	return err
}
