//go:build windows && (amd64 || arm64)

package wasapi

import (
	"errors"
	"slices"
	"sort"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Endpoint identifies a capture endpoint: Name is the human-readable friendly
// name, ID is the opaque WASAPI endpoint-id string that Open accepts verbatim.
type Endpoint struct {
	ID   string
	Name string
}

// propertyKey mirrors PROPERTYKEY (a GUID plus a DWORD property id).
type propertyKey struct {
	fmtid windows.GUID
	pid   uint32
}

// pkeyDeviceFriendlyName is PKEY_Device_FriendlyName.
var pkeyDeviceFriendlyName = propertyKey{
	fmtid: windows.GUID{Data1: 0xA45C254E, Data2: 0xDF1C, Data3: 0x4EFD, Data4: [8]byte{0x80, 0x20, 0x67, 0xD1, 0x46, 0xA8, 0x50, 0xE0}},
	pid:   14,
}

// pkeyDeviceFormat is PKEY_AudioEngine_DeviceFormat, the "Default Format" the user
// picks in the Sound control panel.
var pkeyDeviceFormat = propertyKey{
	fmtid: windows.GUID{Data1: 0xF19F064D, Data2: 0x082C, Data3: 0x4E27, Data4: [8]byte{0xBC, 0x73, 0x68, 0x82, 0xA1, 0xBB, 0x8E, 0x4C}},
	pid:   0,
}

// propVariant is PROPVARIANT (24 bytes on amd64); val holds the pointer union
// member (pwszVal for VT_LPWSTR).
type propVariant struct {
	vt  uint16
	_   [6]byte
	val unsafe.Pointer
	_   [8]byte
}

// vtLPWSTR is VT_LPWSTR: the only PROPVARIANT type whose val union member is a
// wide-string pointer. Any other type must not be dereferenced as one.
const vtLPWSTR = 31

// propVariantBlob is PROPVARIANT holding a BLOB. The size must not be read through
// propVariant.val: a pointer-typed variable holding a small integer makes the Go
// runtime abort ("invalid pointer found on stack") when it grows the stack.
type propVariantBlob struct {
	vt   uint16
	_    [6]byte
	size uint32
	_    uint32
	data unsafe.Pointer
}

// vtBlob is VT_BLOB, the PROPVARIANT type that carries size and data.
const vtBlob = 65

// unknownEndpointName is the friendly-name fallback when the property is
// missing, unreadable, or not a string.
const unknownEndpointName = "Unknown capture endpoint"

// Enumerate returns all ACTIVE capture endpoints, sorted by friendly name. It
// returns an empty slice (not an error) when the machine has no capture
// endpoints, so callers and CI runners without audio hardware behave sanely.
func Enumerate() ([]Endpoint, error) {
	enum, err := createEnumerator()
	if err != nil {
		return nil, err
	}
	defer release(enum)

	coll, err := enumEndpoints(enum, eCapture, deviceStateActive)
	if err != nil {
		return nil, err
	}
	defer release(coll)

	n, err := collectionCount(coll)
	if err != nil {
		return nil, err
	}
	out := make([]Endpoint, 0, n)
	for i := range n {
		dev, err := collectionItem(coll, i)
		if err != nil {
			continue
		}
		id, iderr := deviceID(dev)
		if iderr != nil {
			release(dev)
			continue
		}
		out = append(out, Endpoint{ID: id, Name: deviceFriendlyName(dev)})
		release(dev)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// DefaultCaptureEndpoint returns the id and friendly name of the default
// console capture endpoint, the one Open uses for an empty or "default" device
// id. It exists so a caller can learn which endpoint that alias currently names
// without opening it; the default cannot be found by scanning Enumerate,
// because WASAPI picks it by role rather than by position.
func DefaultCaptureEndpoint() (Endpoint, error) {
	enum, err := createEnumerator()
	if err != nil {
		return Endpoint{}, err
	}
	defer release(enum)

	dev, err := resolveDevice(enum, "")
	if err != nil {
		return Endpoint{}, err
	}
	defer release(dev)

	id, err := deviceID(dev)
	if err != nil {
		return Endpoint{}, err
	}
	return Endpoint{ID: id, Name: deviceFriendlyName(dev)}, nil
}

// resolveDevice returns a device pointer for the given endpoint id, or the
// default capture endpoint when id is "" or "default". An id that GetDevice does not
// take for one, or that names a playback endpoint, is a *BadIDError. An id it does
// not find wraps ErrDeviceGone; that can be a damaged one, because it checks only the
// beginning ("{0.0.1.00000000}." and one more character pass, measured).
// The caller must release the returned device. It is used by Open and by
// DefaultCaptureEndpoint.
func resolveDevice(enum unsafe.Pointer, id string) (unsafe.Pointer, error) {
	if id == "" || id == "default" {
		var dev unsafe.Pointer
		r, _, _ := syscall.SyscallN(methodAddr(enum, mGetDefaultAudioEndpoint),
			uintptr(enum), uintptr(eCapture), uintptr(eConsole), uintptr(unsafe.Pointer(&dev)))
		if h := hresult(uint32(r)); h.failed() {
			return nil, &hresultError{Op: "GetDefaultAudioEndpoint", HR: h}
		}
		return dev, nil
	}
	idw, err := windows.UTF16PtrFromString(id)
	if err != nil {
		return nil, &BadIDError{ID: id, Err: errors.New("it contains a NUL")}
	}
	var dev unsafe.Pointer
	r, _, _ := syscall.SyscallN(methodAddr(enum, mGetDevice),
		uintptr(enum), uintptr(unsafe.Pointer(idw)), uintptr(unsafe.Pointer(&dev)))
	hr, flow := hresult(uint32(r)), uint32(0)
	if !hr.failed() {
		if flow, err = dataFlow(dev); err != nil {
			release(dev)
			return nil, err
		}
	}
	if err := idError(id, hr, flow); err != nil {
		release(dev)
		return nil, err
	}
	return dev, nil
}

// idError returns the error for an id for which GetDevice returned hr and, when that
// is no failure, GetDataFlow returned flow. It is nil for a capture endpoint.
func idError(id string, hr hresult, flow uint32) error {
	failure := &hresultError{Op: "GetDevice", HR: hr}
	switch {
	case hr == hrInvalidArg: // the beginning is not that of an endpoint id
		return &BadIDError{ID: id, Err: failure}
	case hr.failed():
		return failure
	case flow != eCapture:
		return &BadIDError{ID: id, Err: errors.New("it names a playback endpoint")}
	}
	return nil
}

// dataFlow calls IMMEndpoint::GetDataFlow. GetDevice takes the id of a playback
// endpoint too, and such an endpoint even answers IsFormatSupported and Initialize.
func dataFlow(dev unsafe.Pointer) (uint32, error) {
	var ep unsafe.Pointer
	r, _, _ := syscall.SyscallN(methodAddr(dev, mQueryInterface),
		uintptr(dev), uintptr(unsafe.Pointer(&iidIMMEndpoint)), uintptr(unsafe.Pointer(&ep)))
	if h := hresult(uint32(r)); h.failed() {
		return 0, &hresultError{Op: "QueryInterface(IMMEndpoint)", HR: h}
	}
	defer release(ep)
	var flow uint32
	r, _, _ = syscall.SyscallN(methodAddr(ep, mEndpointGetDataFlow),
		uintptr(ep), uintptr(unsafe.Pointer(&flow)))
	if h := hresult(uint32(r)); h.failed() {
		return 0, &hresultError{Op: "IMMEndpoint::GetDataFlow", HR: h}
	}
	return flow, nil
}

// enumEndpoints calls IMMDeviceEnumerator::EnumAudioEndpoints.
func enumEndpoints(enum unsafe.Pointer, dataFlow, stateMask uint32) (unsafe.Pointer, error) {
	var coll unsafe.Pointer
	r, _, _ := syscall.SyscallN(methodAddr(enum, mEnumAudioEndpoints),
		uintptr(enum), uintptr(dataFlow), uintptr(stateMask), uintptr(unsafe.Pointer(&coll)))
	if h := hresult(uint32(r)); h.failed() {
		return nil, &hresultError{Op: "EnumAudioEndpoints", HR: h}
	}
	return coll, nil
}

// collectionCount calls IMMDeviceCollection::GetCount. A failed GetCount is
// returned as an error rather than folded into a zero count, so an enumeration
// failure is not indistinguishable from a machine with no capture endpoints.
func collectionCount(coll unsafe.Pointer) (uint32, error) {
	var n uint32
	r, _, _ := syscall.SyscallN(methodAddr(coll, mCollGetCount), uintptr(coll), uintptr(unsafe.Pointer(&n)))
	if h := hresult(uint32(r)); h.failed() {
		return 0, &hresultError{Op: "IMMDeviceCollection::GetCount", HR: h}
	}
	return n, nil
}

// collectionItem calls IMMDeviceCollection::Item.
func collectionItem(coll unsafe.Pointer, i uint32) (unsafe.Pointer, error) {
	var dev unsafe.Pointer
	r, _, _ := syscall.SyscallN(methodAddr(coll, mCollItem),
		uintptr(coll), uintptr(i), uintptr(unsafe.Pointer(&dev)))
	if h := hresult(uint32(r)); h.failed() {
		return nil, &hresultError{Op: "IMMDeviceCollection::Item", HR: h}
	}
	return dev, nil
}

// deviceID calls IMMDevice::GetId and returns the endpoint id string.
func deviceID(dev unsafe.Pointer) (string, error) {
	var pstr unsafe.Pointer
	r, _, _ := syscall.SyscallN(methodAddr(dev, mDevGetID),
		uintptr(dev), uintptr(unsafe.Pointer(&pstr)))
	if h := hresult(uint32(r)); h.failed() {
		return "", &hresultError{Op: "IMMDevice::GetId", HR: h}
	}
	s := windows.UTF16PtrToString((*uint16)(pstr))
	coTaskFree(pstr)
	return s, nil
}

// readProperty reads a property of dev into pv, a zeroed PROPVARIANT, and reports
// whether it could. After a success the caller must release the value with
// clearProperty.
func readProperty(dev unsafe.Pointer, key *propertyKey, pv unsafe.Pointer) bool {
	var store unsafe.Pointer
	r, _, _ := syscall.SyscallN(methodAddr(dev, mDevOpenPropertyStore),
		uintptr(dev), uintptr(stgmRead), uintptr(unsafe.Pointer(&store)))
	if hresult(uint32(r)).failed() {
		return false
	}
	defer release(store)

	r, _, _ = syscall.SyscallN(methodAddr(store, mPropGetValue),
		uintptr(store), uintptr(unsafe.Pointer(key)), uintptr(pv))
	return !hresult(uint32(r)).failed()
}

// clearProperty frees what the PROPVARIANT at pv holds.
func clearProperty(pv unsafe.Pointer) { _, _, _ = procPropVariantClr.Call(uintptr(pv)) }

// deviceFriendlyName reads PKEY_Device_FriendlyName; on any failure it falls
// back to a placeholder rather than erroring, since a missing friendly name
// should not hide an otherwise usable endpoint.
func deviceFriendlyName(dev unsafe.Pointer) string {
	var pv propVariant
	if !readProperty(dev, &pkeyDeviceFriendlyName, unsafe.Pointer(&pv)) {
		return unknownEndpointName
	}
	defer clearProperty(unsafe.Pointer(&pv))
	// Only VT_LPWSTR carries a wide-string pointer in val; a driver returning any
	// other type (VT_EMPTY, VT_I4, ...) would otherwise be dereferenced as a
	// string pointer and read arbitrary memory.
	if pv.vt != vtLPWSTR || pv.val == nil {
		return unknownEndpointName
	}
	return windows.UTF16PtrToString((*uint16)(pv.val))
}

// deviceFormat returns the header in PKEY_AudioEngine_DeviceFormat, a WAVEFORMATEX
// or WAVEFORMATEXTENSIBLE cut to the size of the latter, or nil when the endpoint
// has none.
func deviceFormat(dev unsafe.Pointer) []byte {
	var pv propVariantBlob
	if !readProperty(dev, &pkeyDeviceFormat, unsafe.Pointer(&pv)) {
		return nil
	}
	defer clearProperty(unsafe.Pointer(&pv))
	if pv.vt != vtBlob || pv.data == nil {
		return nil
	}
	n := min(uintptr(pv.size), unsafe.Sizeof(waveFormatExtensible{}))
	return slices.Clone(unsafe.Slice((*byte)(pv.data), n))
}

// activateAudioClient calls IMMDevice::Activate(IID_IAudioClient).
func activateAudioClient(dev unsafe.Pointer) (unsafe.Pointer, error) {
	var client unsafe.Pointer
	r, _, _ := syscall.SyscallN(methodAddr(dev, mDevActivate),
		uintptr(dev),
		uintptr(unsafe.Pointer(&iidIAudioClient)),
		uintptr(clsctxAll), 0,
		uintptr(unsafe.Pointer(&client)))
	if h := hresult(uint32(r)); h.failed() {
		return nil, &hresultError{Op: "IMMDevice::Activate(IAudioClient)", HR: h}
	}
	return client, nil
}
