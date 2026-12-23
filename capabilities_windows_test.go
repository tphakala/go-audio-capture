//go:build windows && (amd64 || arm64)

package capture

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/tphakala/go-audio-capture/internal/wasapi"
)

// fakeRateEndpoint is a hardware-free rateEndpoint.
type fakeRateEndpoint struct {
	rates  []int
	err    error
	gotCh  int
	gotSF  wasapi.SampleFormat
	closed int
}

func (f *fakeRateEndpoint) SupportedRates(channels int, sf wasapi.SampleFormat) ([]int, error) {
	f.gotCh, f.gotSF = channels, sf
	return f.rates, f.err
}

func (f *fakeRateEndpoint) Close() error {
	f.closed++
	return nil
}

func TestSupportedRates(t *testing.T) {
	const endpointID = "{0.0.1.00000000}.{id}"
	reason := errors.New("it names a playback endpoint")
	tests := []struct {
		name     string
		ep       fakeRateEndpoint
		openErr  error
		channels int
		format   Format
		want     RateSupport
		wantErr  error // compared by value for a typed error
		opens    int
	}{
		{"rates", fakeRateEndpoint{rates: []int{44100, 48000, 96000}}, nil, 2, FormatS32LE,
			RateSupport{Rates: []int{44100, 48000, 96000}, Min: 44100, Max: 96000}, nil, 1},
		{"no rate in this format", fakeRateEndpoint{err: &wasapi.BadFormatError{Channels: 2, Format: wasapi.SampleS32}}, nil, 2, FormatS32LE,
			RateSupport{}, &BadFormatError{Channels: 2, Format: FormatS32LE}, 1},
		{"endpoint missing", fakeRateEndpoint{}, wasapi.ErrDeviceGone, 2, FormatS32LE, RateSupport{}, ErrDeviceGone, 1},
		{"wrong id", fakeRateEndpoint{}, &wasapi.BadIDError{ID: endpointID, Err: reason}, 2, FormatS32LE,
			RateSupport{}, &BadDeviceError{Value: endpointID, Err: reason}, 1},
		{"unplugged during the query", fakeRateEndpoint{err: wasapi.ErrDeviceGone}, nil, 2, FormatS32LE, RateSupport{}, ErrDeviceGone, 1},
		{"exclusive access disabled", fakeRateEndpoint{err: wasapi.ErrExclusiveNotAllowed}, nil, 2, FormatS32LE, RateSupport{}, ErrExclusiveNotAllowed, 1},
		{"format without a WASAPI layout", fakeRateEndpoint{}, nil, 2, FormatS24LE, RateSupport{}, &ConfigError{Field: fieldFormat}, 0},
		{"no channels", fakeRateEndpoint{}, nil, 0, FormatS32LE, RateSupport{}, &ConfigError{Field: "channels"}, 0},
		{"more channels than the header holds", fakeRateEndpoint{}, nil, 16384, FormatS32LE, RateSupport{}, &ConfigError{Field: "channels"}, 0},
	}
	for _, q := range []struct {
		name string
		fn   func(string, int, Format) (RateSupport, error)
	}{
		{"SupportedRates", SupportedRates},
		{"SupportedRatesVerified", SupportedRatesVerified},
	} {
		for _, tt := range tests {
			t.Run(q.name+"/"+tt.name, func(t *testing.T) {
				ep, opens := tt.ep, 0
				prev := openRateEndpoint
				t.Cleanup(func() { openRateEndpoint = prev })
				openRateEndpoint = func(id string) (rateEndpoint, error) {
					opens++
					if id != endpointID {
						t.Errorf("opened %q, want %q", id, endpointID)
					}
					if tt.openErr != nil {
						return nil, tt.openErr
					}
					return &ep, nil
				}

				got, err := q.fn(endpointID, tt.channels, tt.format)
				if ce, ok := errors.AsType[*ConfigError](err); ok {
					ce.Reason = "" // free text
				}
				if !errors.Is(err, tt.wantErr) && !reflect.DeepEqual(err, tt.wantErr) {
					t.Errorf("err = %v, want %v", err, tt.wantErr)
				}
				if !reflect.DeepEqual(got, tt.want) {
					t.Errorf("RateSupport = %+v, want %+v", got, tt.want)
				}
				if opens != tt.opens {
					t.Errorf("opened %d endpoints, want %d", opens, tt.opens)
				}
				if opens == 0 || tt.openErr != nil {
					return
				}
				if ep.closed != 1 {
					t.Errorf("closed %d times, want 1", ep.closed)
				}
				if ep.gotCh != 2 || ep.gotSF != wasapi.SampleS32 {
					t.Errorf("asked for %d ch %v, want 2 ch s32", ep.gotCh, ep.gotSF)
				}
			})
		}
	}
}

// A friendly name is no endpoint id. It goes through the real lookup and is told from a
// missing device.
func TestSupportedRatesRejectsBadID(t *testing.T) {
	if _, err := Devices(); err != nil {
		t.Skipf("enumeration unavailable in this environment: %v", err)
	}
	const id = "Microphone (USB Audio)"
	_, err := SupportedRates(id, 2, FormatS16LE)
	if be, ok := errors.AsType[*BadDeviceError](err); !ok || be.Value != id || strings.Contains(err.Error(), "hw:") {
		t.Errorf("SupportedRates = %v, want *BadDeviceError for %q that suggests no Linux id", err, id)
	}
}
