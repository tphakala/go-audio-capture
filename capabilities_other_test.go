//go:build !linux && !(windows && (amd64 || arm64))

package capture

import (
	"errors"
	"testing"
)

// TestRateQueryStubsReportUnsupported pins that a platform without a backend answers
// both rate queries with ErrCapabilitiesUnsupported. CI runs it as windows/386.
func TestRateQueryStubsReportUnsupported(t *testing.T) {
	for _, query := range []func(string, int, Format) (RateSupport, error){SupportedRates, SupportedRatesVerified} {
		if _, err := query("", 1, FormatS16LE); !errors.Is(err, ErrCapabilitiesUnsupported) {
			t.Errorf("err = %v, want ErrCapabilitiesUnsupported", err)
		}
	}
}
