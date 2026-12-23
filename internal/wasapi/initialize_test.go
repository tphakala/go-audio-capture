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
	if len(f.sizes) == 20 {
		panic("the search does not end")
	}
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
	upTo := func(longest int64) func(buffer, period int64) hresult { // of fewer than 64 periods
		return func(buffer, period int64) hresult {
			if period > longest {
				return hrInvalidDevicePeriod
			}
			return usbAudio1(buffer, period)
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
		{"endpoint's own period", byDefault, fakeInitializer{defPer: 20 * ms, minPer: 3 * ms, hrs: []hresult{sOK}}, [][2]int64{{2000 * ms, 20 * ms}}, sOK},
		{"minimum above the default", byDefault, fakeInitializer{defPer: 10 * ms, minPer: 16 * ms, hrs: []hresult{sOK}}, [][2]int64{{2000 * ms, 16 * ms}}, sOK},
		{"default on usbaudio.sys", byDefault, fakeInitializer{takes: usbAudio1}, [][2]int64{{2000 * ms, 10 * ms}, {2000 * ms, 40 * ms}}, sOK},
		{"1 s on usbaudio.sys", Geometry{Periods: 2, BufferFrames: 48000}, fakeInitializer{takes: usbAudio1}, [][2]int64{{1000 * ms, 10 * ms}, {1000 * ms, 20 * ms}}, sOK},
		{"64 periods on usbaudio.sys", Geometry{Periods: 64, BufferFrames: 960}, fakeInitializer{takes: usbAudio1}, [][2]int64{{640 * ms, 10 * ms}, {640 * ms, 20 * ms}}, sOK},
		{"own period on usbaudio.sys", Geometry{PeriodFrames: 480, Periods: 2, BufferFrames: 96000}, fakeInitializer{takes: usbAudio1}, [][2]int64{{2000 * ms, 10 * ms}, {1000 * ms, 10 * ms}, {630 * ms, 10 * ms}}, sOK},
		{"own period and a short limit", Geometry{PeriodFrames: 480, Periods: 2, BufferFrames: 96000}, fakeInitializer{takes: atMost(200*ms, hrBufferSizeError)},
			[][2]int64{{2000 * ms, 10 * ms}, {1000 * ms, 10 * ms}, {630 * ms, 10 * ms}, {315 * ms, 10 * ms}, {157*ms + 5000, 10 * ms}}, sOK},
		{"short limit", byDefault, fakeInitializer{takes: atMost(50*ms, hrBufferSizeError)},
			[][2]int64{{2000 * ms, 10 * ms}, {2000 * ms, 40 * ms}, {1000 * ms, 40 * ms}, {630 * ms, 10 * ms}, {315 * ms, 10 * ms}, {157*ms + 5000, 10 * ms}, {78*ms + 7500, 10 * ms}, {39*ms + 3750, 10 * ms}}, sOK},
		{"no longer period", byDefault, fakeInitializer{takes: upTo(20 * ms)}, [][2]int64{{2000 * ms, 10 * ms}, {2000 * ms, 40 * ms}, {630 * ms, 10 * ms}}, sOK},
		{"no memory with the longer period", byDefault, fakeInitializer{hrs: []hresult{hrBufferSizeError, hrOutOfMemory, sOK}}, [][2]int64{{2000 * ms, 10 * ms}, {2000 * ms, 40 * ms}, {1000 * ms, 40 * ms}}, sOK},
		{"no memory for 2 s", byDefault, fakeInitializer{takes: atMost(500*ms, hrOutOfMemory)}, [][2]int64{{2000 * ms, 10 * ms}, {1000 * ms, 10 * ms}, {500 * ms, 10 * ms}}, sOK},
		{"own geometry", Geometry{PeriodFrames: 960, Periods: 5, BufferFrames: 2400}, fakeInitializer{hrs: []hresult{sOK}}, [][2]int64{{100 * ms, 20 * ms}}, sOK},
		{"buffer rounded up to whole periods", Geometry{PeriodFrames: 960, Periods: 2, BufferFrames: 2900}, fakeInitializer{hrs: []hresult{sOK}}, [][2]int64{{80 * ms, 20 * ms}}, sOK},
		{"buffer granted before", Geometry{PeriodFrames: 960, Periods: 3, BufferFrames: 3600}, fakeInitializer{hrs: []hresult{sOK}}, [][2]int64{{75 * ms, 20 * ms}}, sOK},
		{"longer than the mode allows", Geometry{PeriodFrames: 96000, Periods: 9, BufferFrames: 2147483647}, fakeInitializer{hrs: []hresult{sOK}}, [][2]int64{{2000 * ms, 1000 * ms}}, sOK},
		{"shorter than the endpoint takes", Geometry{PeriodFrames: 1, Periods: 2, BufferFrames: 960}, fakeInitializer{minPer: 3 * ms, hrs: []hresult{sOK}}, [][2]int64{{21 * ms, 3 * ms}}, sOK},
		{"period raised, as many of them", Geometry{PeriodFrames: 48, Periods: 20, BufferFrames: 960}, fakeInitializer{minPer: 3 * ms, hrs: []hresult{sOK}}, [][2]int64{{60 * ms, 3 * ms}}, sOK},
		{"shorter than 1 ms", Geometry{PeriodFrames: 1, Periods: 2, BufferFrames: 960}, fakeInitializer{hrs: []hresult{sOK}}, [][2]int64{{20 * ms, 1 * ms}}, sOK},
		{"period doubled", byDefault, fakeInitializer{hrs: []hresult{hrInvalidDevicePeriod, hrInvalidDevicePeriod, sOK}},
			[][2]int64{{2000 * ms, 10 * ms}, {2000 * ms, 20 * ms}, {2000 * ms, 40 * ms}}, sOK},
		{"period refused after the buffer", byDefault, fakeInitializer{hrs: []hresult{hrOutOfMemory, hrInvalidDevicePeriod, sOK}},
			[][2]int64{{2000 * ms, 10 * ms}, {1000 * ms, 10 * ms}, {2000 * ms, 20 * ms}}, sOK},
		{"every buffer refused", Geometry{PeriodFrames: 9600, Periods: 2, BufferFrames: 96000}, fakeInitializer{hrs: []hresult{hrBufferSizeError}},
			[][2]int64{{2000 * ms, 200 * ms}, {1000 * ms, 200 * ms}, {500 * ms, 200 * ms}, {400 * ms, 200 * ms}}, hrBufferSizeError},
		{"no memory at all", Geometry{PeriodFrames: 9600, Periods: 2, BufferFrames: 96000}, fakeInitializer{hrs: []hresult{hrOutOfMemory}},
			[][2]int64{{2000 * ms, 200 * ms}, {1000 * ms, 200 * ms}, {500 * ms, 200 * ms}, {400 * ms, 200 * ms}}, hrOutOfMemory},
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
			ge, geometry := errors.AsType[*GeometryError](err)
			if geometry != (tt.want == hrBufferSizeError || tt.want == hrOutOfMemory || tt.want == hrInvalidDevicePeriod) {
				t.Errorf("err = %v, want a *GeometryError only for a refused geometry", err)
			}
			if geometry {
				last := tt.sizes[len(tt.sizes)-1]
				if ge.Rate != 48000 || ge.PeriodFrames != int(48*last[1]/ms) || ge.Periods != int(last[0]/last[1]) {
					t.Errorf("%+v, want the last geometry tried, %v", *ge, last)
				}
			}
			if err == nil && period != tt.sizes[len(tt.sizes)-1][1] {
				t.Errorf("period = %d, want that of the last Initialize", period)
			}
		})
	}
}

// usbaudio.sys rounds the buffer to the nearest whole period, from 6 to 63 of them, other
// drivers round it up to pages. The caller has to get at least the BufferFrames it asked for
// from both, unless its three fields look like those of a Negotiated, and what they granted
// has to come back unchanged when it is asked for again.
func TestReopenKeepsGeometry(t *testing.T) {
	pages := func(frames, _ int) int { return (frames + 1023) / 1024 * 1024 }
	periods := func(frames, period int) int { return max((frames+period/2)/period, 6) * period }
	open := func(rounds func(frames, period int) int, most, rate int, g Geometry) Negotiated {
		var frames int
		f := fakeInitializer{defPer: 101_587, minPer: 29_025, takes: func(buffer, period int64) hresult { // of the HD Audio class driver
			frames = rounds(framesIn(buffer, rate), framesIn(period, rate))
			if frames/framesIn(period, rate) > most {
				return hrBufferSizeError
			}
			return sOK
		}}
		period, err := initializeStream(&f, pcmFormat(rate, 2, SampleS16, layout{validBits: 16}), g)
		if err != nil {
			t.Fatal(err)
		}
		c := &Client{}
		c.granted(Negotiated{Rate: rate}, period, uint32(frames))
		return c.neg
	}
	for _, driver := range []struct {
		name   string
		rounds func(frames, period int) int
		most   int // periods in a buffer
	}{{"pages", pages, 1 << 20}, {"whole periods", periods, 63}} {
		for _, rate := range []int{44100, 48000, 384000} {
			check := func(g Geometry) {
				first := open(driver.rounds, driver.most, rate, g)
				// A period of the caller's own limits the buffer to 63 of them on usbaudio.sys.
				if first.BufferFrames < min(g.BufferFrames, driver.most*max(first.PeriodFrames, 1)) {
					t.Errorf("%s at %d Hz: %+v was granted %+v, want at least the buffer asked for", driver.name, rate, g, first)
				}
				for n, last := 2, first; n < 5; n++ {
					last = open(driver.rounds, driver.most, rate, Geometry{PeriodFrames: last.PeriodFrames, Periods: max(last.Periods, 2), BufferFrames: last.BufferFrames})
					if last != first {
						t.Errorf("%s at %d Hz, %+v: open %d granted %+v, the first %+v", driver.name, rate, g, n, last, first)
						break
					}
				}
			}
			check(Geometry{Periods: 5, BufferFrames: rate / 50})
			check(Geometry{Periods: 20, BufferFrames: rate * 51 / 250})
			check(Geometry{Periods: 65, BufferFrames: rate / 50})
			check(Geometry{PeriodFrames: 448, Periods: 9, BufferFrames: rate / 50})
			for frames := rate / 50; frames < 2*rate; frames += rate / 97 {
				check(Geometry{Periods: 2, BufferFrames: frames})
				check(Geometry{PeriodFrames: rate / 25, Periods: 2, BufferFrames: frames})
				check(Geometry{PeriodFrames: 1, Periods: 2, BufferFrames: frames}) // raised to the minimum
			}
		}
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
