//go:build windows && (amd64 || arm64)

package wasapi

import (
	"errors"
	"slices"
	"testing"
	"time"
)

// hrAlreadyInitialized is AUDCLNT_E_ALREADY_INITIALIZED.
const hrAlreadyInitialized hresult = 0x88890002

// fakeInitializer scripts initializeStream's calls. Like a real client it refuses
// a second Initialize until it is activated again.
type fakeInitializer struct {
	defPer, minPer int64
	periodsErr     error
	takes          func(buffer, period int64) hresult // the answer of a driver with limits; nil uses hrs
	hrs            []hresult                          // result of each Initialize; the last one repeats
	reactivateErr  error

	sizes   [][2]int64             // buffer and period of each Initialize, in 100 ns units
	headers []waveFormatExtensible // of each Initialize
	used    bool
}

func (f *fakeInitializer) devicePeriods() (defPer, minPer int64, err error) {
	return f.defPer, f.minPer, f.periodsErr
}

func (f *fakeInitializer) initialize(h *waveFormatExtensible, buffer, period int64) hresult {
	if f.used {
		return hrAlreadyInitialized
	}
	f.used = true
	f.sizes = append(f.sizes, [2]int64{buffer, period})
	f.headers = append(f.headers, *h)
	if f.takes != nil {
		return f.takes(buffer, period)
	}
	return f.hrs[min(len(f.sizes), len(f.hrs))-1]
}

func (f *fakeInitializer) reactivate() error {
	f.used = false
	return f.reactivateErr
}

// usbAudio1 takes a buffer of fewer than 64 periods, as usbaudio.sys does.
func usbAudio1(buffer, period int64) hresult {
	if (buffer+period/2)/period >= 64 {
		return hrBufferSizeError
	}
	return sOK
}

func TestInitializeStream(t *testing.T) {
	const ms = shortestPeriod
	gone := &hresultError{HR: hrDeviceInvalidated}
	byDefault := Geometry{Periods: 2, BufferFrames: 96000}
	atMost := func(limit int64, hr hresult) func(buffer, period int64) hresult {
		return func(buffer, _ int64) hresult {
			if buffer > limit {
				return hr
			}
			return sOK
		}
	}
	tests := []struct {
		name  string
		g     Geometry
		f     fakeInitializer
		sizes [][2]int64 // buffer and period tried
		want  hresult    // sOK means success
	}{
		{"default", byDefault, fakeInitializer{hrs: []hresult{sOK}}, [][2]int64{{2000 * ms, 10 * ms}}, sOK},
		{"minimum above the default", byDefault, fakeInitializer{defPer: 10 * ms, minPer: 16 * ms, hrs: []hresult{sOK}}, [][2]int64{{2000 * ms, 16 * ms}}, sOK},
		{"default on usbaudio.sys", byDefault, fakeInitializer{takes: usbAudio1}, [][2]int64{{2000 * ms, 10 * ms}, {2000 * ms, 40 * ms}}, sOK},
		{"1 s on usbaudio.sys", Geometry{Periods: 2, BufferFrames: 48000}, fakeInitializer{takes: usbAudio1}, [][2]int64{{1000 * ms, 10 * ms}, {1000 * ms, 20 * ms}}, sOK},
		{"own period on usbaudio.sys", Geometry{PeriodFrames: 480, Periods: 2, BufferFrames: 96000}, fakeInitializer{takes: usbAudio1}, [][2]int64{{2000 * ms, 10 * ms}, {630 * ms, 10 * ms}}, sOK},
		{"no memory for 2 s", byDefault, fakeInitializer{takes: atMost(500*ms, hrOutOfMemory)}, [][2]int64{{2000 * ms, 10 * ms}, {1000 * ms, 10 * ms}, {500 * ms, 10 * ms}}, sOK},
		{"own geometry", Geometry{PeriodFrames: 960, Periods: 5, BufferFrames: 2400}, fakeInitializer{hrs: []hresult{sOK}}, [][2]int64{{100 * ms, 20 * ms}}, sOK},
		{"buffer rounded up to whole periods", Geometry{PeriodFrames: 960, Periods: 2, BufferFrames: 2400}, fakeInitializer{hrs: []hresult{sOK}}, [][2]int64{{60 * ms, 20 * ms}}, sOK},
		{"longer than the mode allows", Geometry{PeriodFrames: 96000, Periods: 9, BufferFrames: 2147483647}, fakeInitializer{hrs: []hresult{sOK}}, [][2]int64{{2000 * ms, 1000 * ms}}, sOK},
		{"shorter than the endpoint takes", Geometry{PeriodFrames: 1, Periods: 2, BufferFrames: 960}, fakeInitializer{minPer: 3 * ms, hrs: []hresult{sOK}}, [][2]int64{{21 * ms, 3 * ms}}, sOK},
		{"period doubled", byDefault, fakeInitializer{hrs: []hresult{hrInvalidDevicePeriod, hrInvalidDevicePeriod, sOK}},
			[][2]int64{{2000 * ms, 10 * ms}, {2000 * ms, 20 * ms}, {2000 * ms, 40 * ms}}, sOK},
		{"period refused after the buffer", byDefault, fakeInitializer{hrs: []hresult{hrBufferSizeError, hrBufferSizeError, hrInvalidDevicePeriod, sOK}},
			[][2]int64{{2000 * ms, 10 * ms}, {2000 * ms, 40 * ms}, {1000 * ms, 40 * ms}, {2000 * ms, 80 * ms}}, sOK},
		{"every buffer refused", Geometry{PeriodFrames: 9600, Periods: 2, BufferFrames: 96000}, fakeInitializer{hrs: []hresult{hrBufferSizeError}},
			[][2]int64{{2000 * ms, 200 * ms}, {1000 * ms, 200 * ms}, {500 * ms, 200 * ms}, {400 * ms, 200 * ms}}, hrBufferSizeError},
		{"every period refused", Geometry{PeriodFrames: 9600, Periods: 2, BufferFrames: 96000}, fakeInitializer{hrs: []hresult{hrInvalidDevicePeriod}},
			[][2]int64{{2000 * ms, 200 * ms}, {2000 * ms, 400 * ms}, {2000 * ms, 800 * ms}, {2000 * ms, 1000 * ms}}, hrInvalidDevicePeriod},
		{"GetDevicePeriod fails", byDefault, fakeInitializer{periodsErr: gone}, nil, hrDeviceInvalidated},
		{"no geometry problem", byDefault, fakeInitializer{hrs: []hresult{hrDeviceInUse}}, [][2]int64{{2000 * ms, 10 * ms}}, hrDeviceInUse},
		{"reactivation fails", byDefault, fakeInitializer{reactivateErr: gone, hrs: []hresult{hrBufferSizeError}}, [][2]int64{{2000 * ms, 10 * ms}}, hrDeviceInvalidated},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			header := pcmFormat(48000, 2, SampleS32, layout{validBits: 24, mask: 0x3})
			period, err := initializeStream(&tt.f, header, tt.g)
			if !slices.Equal(tt.f.sizes, tt.sizes) {
				t.Errorf("sizes tried = %v, want %v", tt.f.sizes, tt.sizes)
			}
			for i, h := range tt.f.headers {
				if h != *header {
					t.Errorf("header of Initialize %d = %+v, want %+v", i+1, h, *header)
				}
			}
			got := sOK
			if he, ok := errors.AsType[*hresultError](err); ok {
				got = he.HR
			}
			if got != tt.want || (err == nil) != (tt.want == sOK) {
				t.Errorf("err = %v, want %s", err, tt.want.name())
			}
			if _, geometry := errors.AsType[*GeometryError](err); geometry != (tt.want == hrBufferSizeError || tt.want == hrInvalidDevicePeriod) {
				t.Errorf("err = %v, want a *GeometryError only for a refused geometry", err)
			}
			if err == nil && period != tt.sizes[len(tt.sizes)-1][1] {
				t.Errorf("period = %d, want that of the last Initialize", period)
			}
		})
	}
}

func TestGranted(t *testing.T) {
	for _, tt := range []struct {
		period int64
		frames uint32
		want   Negotiated
	}{
		// The HD Audio class driver: its default period is 448 frames at 44.1 kHz.
		{101_587, 96256, Negotiated{PeriodFrames: 488, Periods: 197, BufferFrames: 96256}},
		{100_000, 1024, Negotiated{PeriodFrames: 480, Periods: 2, BufferFrames: 1024}},
		{400_000, 480, Negotiated{PeriodFrames: 1920, Periods: 1, BufferFrames: 480}},
	} {
		c := &Client{}
		c.granted(Negotiated{Rate: 48000}, tt.period, tt.frames)
		tt.want.Rate = 48000
		if c.neg != tt.want || c.period != time.Duration(tt.period)*100 {
			t.Errorf("period %d, %d frames: %+v with a period of %v, want %+v", tt.period, tt.frames, c.neg, c.period, tt.want)
		}
	}
}
