//go:build !linux && !(windows && (amd64 || arm64))

package capture

// SupportedRates is implemented on Linux and on Windows (amd64 and arm64). On every
// other platform it returns ErrCapabilitiesUnsupported so callers can fall back to
// a static rate list.
func SupportedRates(device string, channels int, format Format) (RateSupport, error) {
	_ = device
	_ = channels
	_ = format
	return RateSupport{}, ErrCapabilitiesUnsupported
}

// SupportedRatesVerified is implemented on Linux and on Windows (amd64 and arm64).
// On every other platform it returns ErrCapabilitiesUnsupported so callers can fall
// back to a static rate list, matching SupportedRates.
func SupportedRatesVerified(device string, channels int, format Format) (RateSupport, error) {
	_ = device
	_ = channels
	_ = format
	return RateSupport{}, ErrCapabilitiesUnsupported
}
