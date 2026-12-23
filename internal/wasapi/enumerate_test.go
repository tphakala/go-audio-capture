//go:build windows && (amd64 || arm64)

package wasapi

import (
	"errors"
	"reflect"
	"testing"
)

const eRender = 0 // EDataFlow.eRender

// An id that can never name a capture endpoint is told from one that is not found.
func TestIDError(t *testing.T) {
	getDevice := func(hr hresult) error { return &hresultError{Op: "GetDevice", HR: hr} }
	tests := []struct {
		name string
		hr   hresult // from GetDevice
		flow uint32
		want error
	}{
		{"capture endpoint", sOK, eCapture, nil},
		{"playback endpoint", sOK, eRender, &BadIDError{ID: "id", Err: errors.New("it names a playback endpoint")}},
		{"no endpoint id", hrInvalidArg, 0, &BadIDError{ID: "id", Err: getDevice(hrInvalidArg)}},
		{"not found", hrNotFound, 0, getDevice(hrNotFound)}, // wraps ErrDeviceGone
		{"other failure", hrRPCChangedMode, 0, getDevice(hrRPCChangedMode)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := idError("id", tt.hr, tt.flow); !reflect.DeepEqual(err, tt.want) {
				t.Errorf("idError = %v, want %v", err, tt.want)
			}
		})
	}
}

// A string with a NUL cannot be passed to GetDevice, so it never gets there.
func TestResolveDeviceRejectsNUL(t *testing.T) {
	_, err := resolveDevice(nil, "id\x00")
	if _, ok := errors.AsType[*BadIDError](err); !ok {
		t.Errorf("resolveDevice = %v, want *BadIDError", err)
	}
}

// TestResolveDeviceByID looks up the first active playback and capture endpoint of this
// machine by its id. It skips where there is none, as on GitHub's Windows runners.
func TestResolveDeviceByID(t *testing.T) {
	for name, flow := range map[string]uint32{"playback": eRender, "capture": eCapture} {
		t.Run(name, func(t *testing.T) {
			enum, err := createEnumerator()
			if err != nil {
				t.Skip(err)
			}
			defer release(enum)
			coll, err := enumEndpoints(enum, flow, deviceStateActive)
			if err != nil {
				t.Skip(err)
			}
			defer release(coll)
			dev, err := collectionItem(coll, 0)
			if err != nil {
				t.Skipf("no active endpoint: %v", err)
			}
			defer release(dev)
			id, err := deviceID(dev)
			if err != nil {
				t.Fatal(err)
			}
			got, err := resolveDevice(enum, id)
			defer release(got)
			_, bad := errors.AsType[*BadIDError](err)
			if want := flow == eRender; bad != want || (err != nil) != want {
				t.Errorf("resolveDevice = %v, want *BadIDError for a playback endpoint only", err)
			}
		})
	}
}
