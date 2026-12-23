//go:build windows && (amd64 || arm64)

package wasapi

import (
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ---- HRESULT ---------------------------------------------------------------

// hresult is a COM HRESULT. The high bit (0x80000000) marks a failure; the same
// bit pattern is used success or failure, so hresult is unsigned and failed()
// tests the severity bit rather than sign.
type hresult uint32

func (h hresult) failed() bool { return h&0x80000000 != 0 }

// Well-known HRESULTs this backend classifies. The AUDCLNT_* codes are from
// audioclient.h; the rest are standard COM/RPC codes.
const (
	sOK    hresult = 0x00000000
	sFALSE hresult = 0x00000001

	hrRPCChangedMode hresult = 0x80010106 // RPC_E_CHANGED_MODE
	// E_NOTFOUND, HRESULT_FROM_WIN32(ERROR_NOT_FOUND). GetDefaultAudioEndpoint
	// returns it when no endpoint of the requested role exists, and GetDevice
	// when the named endpoint id is not present: both mean the device is gone.
	hrNotFound hresult = 0x80070490
	// E_ACCESSDENIED: Initialize returns it when the microphone privacy setting
	// keeps the application off the endpoint (Activate still succeeds).
	hrAccessDenied hresult = 0x80070005
	// E_INVALIDARG. IsFormatSupported documents it for a bad share mode, which is
	// constant here, so from a driver it can only be about the format.
	hrInvalidArg  hresult = 0x80070057
	hrOutOfMemory hresult = 0x8007000E // E_OUTOFMEMORY

	// AUDCLNT_E_* values are MAKE_HRESULT(SEVERITY_ERROR, FACILITY_AUDCLNT=0x889, n),
	// so the low byte is the audioclient.h ordinal n.
	hrUnsupportedFormat    hresult = 0x88890008 // AUDCLNT_E_UNSUPPORTED_FORMAT (n=0x08)
	hrExclusiveNotAllowed  hresult = 0x8889000E // AUDCLNT_E_EXCLUSIVE_MODE_NOT_ALLOWED (n=0x0E)
	hrDeviceInUse          hresult = 0x8889000A // AUDCLNT_E_DEVICE_IN_USE (n=0x0A)
	hrBufferSizeNotAligned hresult = 0x88890019 // AUDCLNT_E_BUFFER_SIZE_NOT_ALIGNED (n=0x19)
	hrDeviceInvalidated    hresult = 0x88890004 // AUDCLNT_E_DEVICE_INVALIDATED (n=0x04)
	hrNotInitialized       hresult = 0x88890001 // AUDCLNT_E_NOT_INITIALIZED
	hrEndpointCreateFailed hresult = 0x8889000F // AUDCLNT_E_ENDPOINT_CREATE_FAILED (n=0x0F)
	hrServiceNotRunning    hresult = 0x88890010 // AUDCLNT_E_SERVICE_NOT_RUNNING (n=0x10)
	hrBufferSizeError      hresult = 0x88890016 // AUDCLNT_E_BUFFER_SIZE_ERROR (n=0x16)
	hrCPUUsageExceeded     hresult = 0x88890017 // AUDCLNT_E_CPUUSAGE_EXCEEDED (n=0x17)
	hrBufferError          hresult = 0x88890018 // AUDCLNT_E_BUFFER_ERROR (n=0x18)
	hrInvalidDevicePeriod  hresult = 0x88890020 // AUDCLNT_E_INVALID_DEVICE_PERIOD (n=0x20)
	hrResourcesInvalidated hresult = 0x88890026 // AUDCLNT_E_RESOURCES_INVALIDATED (n=0x26)
	hrBufferEmpty          hresult = 0x08890001 // AUDCLNT_S_BUFFER_EMPTY (success)
)

// ---- GUIDs -----------------------------------------------------------------

var (
	clsidMMDeviceEnumerator = windows.GUID{Data1: 0xBCDE0395, Data2: 0xE52F, Data3: 0x467C, Data4: [8]byte{0x8E, 0x3D, 0xC4, 0x57, 0x92, 0x91, 0x69, 0x2E}}
	iidIMMDeviceEnumerator  = windows.GUID{Data1: 0xA95664D2, Data2: 0x9614, Data3: 0x4F35, Data4: [8]byte{0xA7, 0x46, 0xDE, 0x8D, 0xB6, 0x36, 0x17, 0xE6}}
	iidIMMEndpoint          = windows.GUID{Data1: 0x1BE09788, Data2: 0x6894, Data3: 0x4089, Data4: [8]byte{0x85, 0x86, 0x9A, 0x2A, 0x6C, 0x26, 0x5A, 0xC5}}
	iidIAudioClient         = windows.GUID{Data1: 0x1CB9AD4C, Data2: 0xDBFA, Data3: 0x4C32, Data4: [8]byte{0xB1, 0x78, 0xC2, 0xF5, 0x68, 0xA7, 0x03, 0xB2}}
	iidIAudioCaptureClient  = windows.GUID{Data1: 0xC8ADBD64, Data2: 0xE71E, Data3: 0x48A0, Data4: [8]byte{0xA4, 0xDE, 0x18, 0x5C, 0x39, 0x5C, 0xD3, 0x17}}
)

// ---- vtable method indices --------------------------------------------------

const (
	// IUnknown
	mQueryInterface = 0
	mRelease        = 2

	// IMMDeviceEnumerator
	mEnumAudioEndpoints      = 3
	mGetDefaultAudioEndpoint = 4
	mGetDevice               = 5

	// IMMDeviceCollection
	mCollGetCount = 3
	mCollItem     = 4

	// IMMDevice
	mDevActivate          = 3
	mDevOpenPropertyStore = 4
	mDevGetID             = 5
	mDevGetState          = 6

	// IMMEndpoint
	mEndpointGetDataFlow = 3

	// IPropertyStore
	mPropGetValue = 5

	// IAudioClient
	mClientInitialize        = 3
	mClientGetBufferSize     = 4
	mClientIsFormatSupported = 7
	mClientGetDevicePeriod   = 9
	mClientStart             = 10
	mClientStop              = 11
	mClientGetService        = 14

	// IAudioCaptureClient
	mCaptureGetBuffer     = 3
	mCaptureReleaseBuffer = 4
)

// ---- COM constants ----------------------------------------------------------

const (
	coinitMultithreaded = 0x0
	clsctxAll           = 0x17
	stgmRead            = 0x0

	eCapture = 1 // EDataFlow.eCapture
	eConsole = 0 // ERole.eConsole

	deviceStateActive = 0x1

	shareModeExclusive = 1
)

// ---- system procs -----------------------------------------------------------

var (
	modole32           = windows.NewLazySystemDLL("ole32.dll")
	procCoInitializeEx = modole32.NewProc("CoInitializeEx")
	procCoCreate       = modole32.NewProc("CoCreateInstance")
	procCoTaskMemFree  = modole32.NewProc("CoTaskMemFree")
	procPropVariantClr = modole32.NewProc("PropVariantClear")
)

// initOnce ensures COM is initialized exactly once for the process.
var (
	initOnce sync.Once
	errInit  error
)

// ensureCOM initializes COM as multithreaded (MTA) once. A host process that
// already initialized COM as STA yields RPC_E_CHANGED_MODE, which is tolerated:
// the enumerator and audio-client calls work in either apartment.
func ensureCOM() error {
	initOnce.Do(func() {
		r, _, _ := procCoInitializeEx.Call(0, coinitMultithreaded)
		if h := hresult(uint32(r)); h.failed() && h != hrRPCChangedMode {
			errInit = &hresultError{Op: "CoInitializeEx", HR: h}
		}
	})
	return errInit
}

// ---- vtable call plumbing ---------------------------------------------------
//
// A COM interface pointer is held as unsafe.Pointer to the object, whose first
// machine word is a pointer to its vtable (an array of method addresses). We
// keep object references as unsafe.Pointer (never uintptr) so the conversions
// fed to syscall.SyscallN are the compiler-recognized, GC-safe
// uintptr(unsafe.Pointer(x)) form, and no uintptr is ever converted back to a
// pointer. methodAddr reads the i'th vtable slot without any uintptr->pointer
// round-trip. The [64] bound comfortably exceeds every interface used here.

func methodAddr(obj unsafe.Pointer, index int) uintptr {
	vtbl := *(**[64]uintptr)(obj)
	return vtbl[index]
}

// coTaskFree frees memory returned by COM (allocated with CoTaskMemAlloc).
func coTaskFree(p unsafe.Pointer) {
	if p != nil {
		_, _, _ = procCoTaskMemFree.Call(uintptr(p))
	}
}

// release calls IUnknown::Release on a COM object.
func release(obj unsafe.Pointer) {
	if obj != nil {
		_, _, _ = syscall.SyscallN(methodAddr(obj, mRelease), uintptr(obj))
	}
}

// createEnumerator instantiates the MMDeviceEnumerator singleton.
func createEnumerator() (unsafe.Pointer, error) {
	if err := ensureCOM(); err != nil {
		return nil, err
	}
	var enum unsafe.Pointer
	r, _, _ := procCoCreate.Call(
		uintptr(unsafe.Pointer(&clsidMMDeviceEnumerator)),
		0, clsctxAll,
		uintptr(unsafe.Pointer(&iidIMMDeviceEnumerator)),
		uintptr(unsafe.Pointer(&enum)),
	)
	if h := hresult(uint32(r)); h.failed() {
		return nil, &hresultError{Op: "CoCreateInstance(MMDeviceEnumerator)", HR: h}
	}
	return enum, nil
}
