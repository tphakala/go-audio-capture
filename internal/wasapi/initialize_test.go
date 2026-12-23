//go:build windows && (amd64 || arm64)

package wasapi

import (
	"errors"
	"slices"
	"testing"
)

// hrAlreadyInitialized is AUDCLNT_E_ALREADY_INITIALIZED.
const hrAlreadyInitialized hresult = 0x88890002

// fakeInitializer scripts initializeStream's calls. Like a real client it refuses
// a second Initialize until it is activated again, and only a client that had one
// knows the aligned size.
type fakeInitializer struct {
	defPer, minPer int64
	periodsErr     error
	hrs            []hresult // result of each Initialize; the last one repeats
	frames         uint32
	framesErr      error
	reactivateErr  error

	durs    []int64
	headers []waveFormatExtensible // of each Initialize
	used    bool
}

func (f *fakeInitializer) devicePeriods() (defPer, minPer int64, err error) {
	return f.defPer, f.minPer, f.periodsErr
}

func (f *fakeInitializer) initialize(h *waveFormatExtensible, dur int64) hresult {
	if f.used {
		return hrAlreadyInitialized
	}
	f.used = true
	f.durs = append(f.durs, dur)
	f.headers = append(f.headers, *h)
	return f.hrs[min(len(f.durs), len(f.hrs))-1]
}

func (f *fakeInitializer) bufferFrames() (uint32, error) {
	if !f.used {
		return 0, &hresultError{HR: hrNotInitialized}
	}
	return f.frames, f.framesErr
}

func (f *fakeInitializer) reactivate() error {
	f.used = false
	return f.reactivateErr
}

func TestInitializeStream(t *testing.T) {
	gone := &hresultError{HR: hrDeviceInvalidated}
	tests := []struct {
		name string
		f    fakeInitializer
		durs []int64
		want hresult // sOK means success
	}{
		{"minimum above the default", fakeInitializer{defPer: 100_000, minPer: 150_000, hrs: []hresult{sOK}},
			[]int64{150_000}, sOK},
		{"no period reported", fakeInitializer{hrs: []hresult{sOK}},
			[]int64{100_000}, sOK},
		{"doubled, then aligned", fakeInitializer{defPer: 100_000, minPer: 30_000, frames: 1056,
			hrs: []hresult{hrInvalidDevicePeriod, hrInvalidDevicePeriod, hrBufferSizeNotAligned, sOK}},
			[]int64{100_000, 200_000, 400_000, 220_000}, sOK},
		{"never accepted", fakeInitializer{defPer: 100_000, minPer: 30_000, hrs: []hresult{hrInvalidDevicePeriod}},
			[]int64{100_000, 200_000, 400_000, 800_000, 1_600_000, 3_200_000, 5_000_000}, hrInvalidDevicePeriod},
		{"GetDevicePeriod fails", fakeInitializer{periodsErr: gone, hrs: []hresult{sOK}},
			nil, hrDeviceInvalidated},
		{"GetBufferSize fails", fakeInitializer{defPer: 100_000, framesErr: gone, hrs: []hresult{hrBufferSizeNotAligned}},
			[]int64{100_000}, hrDeviceInvalidated},
		{"reactivation for a longer period fails", fakeInitializer{defPer: 100_000, reactivateErr: gone, hrs: []hresult{hrInvalidDevicePeriod}},
			[]int64{100_000}, hrDeviceInvalidated},
		{"reactivation for the aligned period fails", fakeInitializer{defPer: 100_000, frames: 1056, reactivateErr: gone, hrs: []hresult{hrBufferSizeNotAligned}},
			[]int64{100_000}, hrDeviceInvalidated},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			header := pcmFormat(48000, 2, SampleS32, layout{validBits: 24, mask: 0x3})
			err := initializeStream(&tt.f, header)
			if !slices.Equal(tt.f.durs, tt.durs) {
				t.Errorf("periods tried = %v, want %v", tt.f.durs, tt.durs)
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
		})
	}
}
