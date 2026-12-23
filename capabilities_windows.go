//go:build windows && (amd64 || arm64)

package capture

import "github.com/tphakala/go-audio-capture/internal/wasapi"

// rateEndpoint is the capability-query seam that SupportedRates drives;
// *wasapi.Client satisfies it, and tests inject a fake. It is separate from the
// stream seam because a query opens and closes its own endpoint rather than
// driving a live Stream.
type rateEndpoint interface {
	SupportedRates(channels int, sf wasapi.SampleFormat) ([]int, error)
	Close() error
}

// openRateEndpoint is a package var so tests can substitute a fake endpoint.
var openRateEndpoint = func(id string) (rateEndpoint, error) {
	return wasapi.Open(id)
}

// SupportedRates reports which sample rates the endpoint accepts in exclusive mode
// for the given channel count and format, out of the standard rates and the rate of
// its default format. device is an endpoint id, or "" / "default" for the default
// capture endpoint.
//
// It asks the driver with IsFormatSupported and initializes nothing, so it also
// answers while another application holds the endpoint, and does not disturb that
// capture. A list therefore does not prove that Open succeeds: Open can still fail
// with ErrDeviceInUse, and with ErrAccessDenied when the microphone privacy setting
// is off, which the query does not notice.
//
// A channel count and format the endpoint refuses at all of these rates yield
// *BadFormatError, so a nil error comes with at least one rate. FormatS24LE, which
// WASAPI does not have, and a channel count out of range yield *ConfigError before
// the endpoint is opened. An endpoint that is missing or removed during the query,
// or a stopped audio service, yields ErrDeviceGone, an id that Windows does not take
// for an endpoint id, or that names a playback endpoint, *BadDeviceError, and an
// endpoint with exclusive access disabled ErrExclusiveNotAllowed. An endpoint that
// stays present but contradicts itself when it is asked again (it refuses a format it
// took, or takes its default format only after a refusal) could give a short list, so
// an error that fits none of these and names IsFormatSupported is returned instead.
func SupportedRates(device string, channels int, format Format) (RateSupport, error) {
	sf, err := validateLayout(channels, format)
	if err != nil {
		return RateSupport{}, err
	}
	ep, err := openRateEndpoint(device)
	if err != nil {
		return RateSupport{}, translateWASAPIError(err, format)
	}
	defer func() { _ = ep.Close() }()
	rates, err := ep.SupportedRates(channels, sf)
	if err != nil {
		return RateSupport{}, translateWASAPIError(err, format)
	}
	return RateSupport{Rates: rates, Min: rates[0], Max: rates[len(rates)-1]}, nil
}

// SupportedRatesVerified is the same query as SupportedRates on Windows. It does
// not commit the rates as it does on Linux: initializing an endpoint fails while
// another application holds it, and on some USB devices also right after the
// previous client was released.
func SupportedRatesVerified(device string, channels int, format Format) (RateSupport, error) {
	return SupportedRates(device, channels, format)
}
