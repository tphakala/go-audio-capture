//go:build !linux && !(windows && (amd64 || arm64))

package capture

// deviceIDForms completes the text of BadDeviceError, which nothing returns here.
const deviceIDForms = "a platform with a capture backend"

// SupportedRates returns ErrCapabilitiesUnsupported on this platform.
func SupportedRates(device string, channels int, format Format) (RateSupport, error) {
	_ = device
	_ = channels
	_ = format
	return RateSupport{}, ErrCapabilitiesUnsupported
}

// SupportedRatesVerified returns ErrCapabilitiesUnsupported on this platform.
func SupportedRatesVerified(device string, channels int, format Format) (RateSupport, error) {
	_ = device
	_ = channels
	_ = format
	return RateSupport{}, ErrCapabilitiesUnsupported
}
