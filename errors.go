package capture

import (
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// ErrClosed is returned by Stream.Start and Stream.Read once the stream has been
// closed, and on Linux by every method of a Controls handle except Close once it
// has been closed (a second Close returns nil). On other platforms OpenControls
// returns ErrCapabilitiesUnsupported and no handle exists.
var ErrClosed = errors.New("capture: closed")

// ErrExclusiveNotAllowed reports that the device cannot be opened for exclusive
// capture because exclusive access is disabled for it (Windows: "Allow
// applications to take exclusive control of this device" is unchecked). Open and
// the rate queries return it.
var ErrExclusiveNotAllowed = errors.New("capture: exclusive access disabled for this device")

// ErrAccessDenied reports that Windows refuses the application access to the
// device: the microphone privacy setting (Settings, Privacy & security,
// Microphone, which has a separate switch for desktop apps) is off. Open returns
// it; SupportedRates does not notice the setting and still lists the rates. On
// Linux a device node the process may not open fails with an error that wraps
// EACCES instead.
var ErrAccessDenied = errors.New("capture: access to the device denied (check the microphone privacy settings in Windows)")

// ErrDeviceInUse reports that the device is held exclusively by another
// application. On Windows only Open returns it: the rate queries answer for a held
// device too. On Linux, a busy card that is no longer the unit a stable id
// resolved to is reported as ErrDeviceGone instead.
var ErrDeviceInUse = errors.New("capture: device is in use by another application")

// ErrDeviceGone reports that the device disappeared (unplugged, disabled, or
// otherwise invalidated). Open, Start, and Read all return it when the device is
// missing or removed. On Linux, Read also returns it at the recovery cap when
// one PVERSION probe finds the device gone. SupportedRates and
// SupportedRatesVerified return it for a query against a device that is gone or
// was removed mid-query. Resolve returns it wrapped in a *DeviceNotFoundError
// (which unwraps to it) when an id matches nothing present. A caller can
// therefore retire the device with errors.Is(err, ErrDeviceGone) at any point
// from resolution through the stream lifecycle. On Linux, OpenControls and the
// Controls methods return it when the card behind the control device is gone,
// or, for a DeviceInfo with a stable id, is no longer the unit it named; a
// numeric hw:N,D id is not verified against a unit. Also on Linux, a removal
// still in progress can come back as a raw errno instead of ErrDeviceGone.
// Known cases: an ioctl that fails with EBADFD, EIO or EPIPE in Open, Start,
// Read's recovery or a rate query is probed and returned as is when the driver
// has not finished disconnecting the device within 100 ms, a control call that
// fails with any errno but those of a missing element or a denied access is
// probed the same way for up to 400 ms and otherwise keeps its error (from Set
// this can be a *ControlValueError), and an open of the device node that fails
// with EIO during a removal is returned at once. On Windows Open, Start, Read and
// the rate queries also return it when the audio service is not running. Windows
// can take a few seconds to report an unplug, and a parked Read returns then.
var ErrDeviceGone = errors.New("capture: device is gone")

// ErrDeviceStalled reports that the device stopped delivering audio while a check
// did not find it gone (on Linux a PVERSION probe, on Windows the endpoint state;
// a device the check finds gone is reported as ErrDeviceGone instead, and a passed
// check does not prove the device is healthy): Stream.Read on Linux returns it
// (wrapped in a *StallError) when a read stall repeats after a restart, or when
// recovery repeats without any frames being delivered, and (wrapped in a
// *ShortfallError) when the device delivers markedly fewer frames than its rate
// for the time it ran. On Windows Read returns it (wrapped in a
// *StallError) when it got no frame for about 5 s from an endpoint that is still
// active; it does not restart the stream first. The stream is unusable; Close it
// and Open a new one.
var ErrDeviceStalled = errors.New("capture: device stopped delivering audio")

// ErrCapabilitiesUnsupported reports that a device capability feature is not
// implemented on this platform: hardware controls (OpenControls and the Controls
// methods) exist on Linux only, and capability queries such as SupportedRates on
// Linux and on Windows (amd64 and arm64). Callers should fall back to a static rate
// list, or to leaving the gain alone. It is about the platform: on Linux a device
// that merely lacks a control reports ErrControlNotFound instead.
var ErrCapabilitiesUnsupported = errors.New("capture: not supported on this platform")

// ErrControlNotFound reports that a hardware control element does not exist on
// the device: no element has the requested id, or no element matches the capture
// volume rule. It is matched with errors.Is on *ControlNotFoundError. Hardware
// controls exist on Linux only; elsewhere OpenControls returns
// ErrCapabilitiesUnsupported instead.
var ErrControlNotFound = errors.New("capture: no such control")

// BadDeviceError reports a device id that is not in any accepted form. On Linux
// those are the stable forms "usb:vid:pid:s=serial:if=n,dev",
// "usb:vid:pid:p=port:if=n,dev" and "hw:CARD=name,DEV=dev", plus the
// current-boot "hw:card,device" (or "card,device", or "hw:card"). The id is
// malformed, as opposed to well-formed but not currently present, which is
// *DeviceNotFoundError. On Windows Open and the rate queries return it for an id that
// Windows does not take for an endpoint id, and for the id of a playback endpoint.
// Windows checks only the beginning, so an id that was cut off is ErrDeviceGone.
//
// Err names the specific reason the id was rejected (which separator was
// missing, which field was not a number, a malformed percent-escape, and so
// on); BadDeviceError unwraps to it. It matches the other typed errors in this
// file, each of which carries the detail that produced it (BadRateError has
// Min/Max, BadFormatError has Rate/Channels/Format and the accepted channel
// range, GeometryError has the period geometry and the driver's error,
// AmbiguousDeviceError has Matches). Err is nil only for a value built without a reason.
type BadDeviceError struct {
	Value string
	Err   error
}

func (e *BadDeviceError) Error() string {
	want := "hw:card,device, hw:CARD=name,DEV=dev, or usb:vid:pid:..."
	if runtime.GOOS == "windows" {
		want = "the ID of an entry of Devices"
	}
	if e.Err != nil {
		return fmt.Sprintf("capture: invalid device id %q: %v (want %s)", e.Value, e.Err, want)
	}
	return fmt.Sprintf("capture: invalid device id %q (want %s)", e.Value, want)
}

// Unwrap reports the specific parse failure so errors.Is and errors.As can
// reach it.
func (e *BadDeviceError) Unwrap() error { return e.Err }

// DeviceNotFoundError reports a well-formed device id that matches no device
// currently present: the hardware it names is unplugged, powered off, or was
// never attached to this machine. It unwraps to ErrDeviceGone, so a caller that
// already retires a device with errors.Is(err, ErrDeviceGone) needs no change,
// while one that wants to tell a resolve-time absence (an id that resolved to
// nothing) from a runtime invalidation (a device lost mid-stream) can use
// errors.As. On Windows only Resolve returns it, for every id that matches no active
// capture endpoint, so also for a malformed one and that of a playback endpoint.
type DeviceNotFoundError struct {
	ID string
}

func (e *DeviceNotFoundError) Error() string {
	return fmt.Sprintf("capture: no device matches id %q", e.ID)
}

// Unwrap reports ErrDeviceGone so errors.Is(err, ErrDeviceGone) holds.
func (e *DeviceNotFoundError) Unwrap() error { return ErrDeviceGone }

// StallError is the concrete error behind ErrDeviceStalled. Recoveries is the
// number of recoveries attempted in the failing Read, none of which delivered
// frames. On Linux Err is the last READI_FRAMES errno (EIO for a timeout, EPIPE
// for an overrun, ESTRPIPE for a suspend). On Windows Recoveries is 0, because
// Read does not restart the stream, and Err names the GetBuffer failure when
// there was one. It unwraps to both ErrDeviceStalled and Err.
type StallError struct {
	Recoveries int
	Err        error
}

func (e *StallError) Error() string {
	if e.Recoveries == 0 {
		return fmt.Sprintf("capture: device stalled: %v", e.Err)
	}
	return fmt.Sprintf("capture: device stalled: no audio after %d recovery attempt(s) (READI_FRAMES: %v)", e.Recoveries, e.Err)
}

// Unwrap reports ErrDeviceStalled and Err, so errors.Is matches both.
func (e *StallError) Unwrap() []error { return []error{ErrDeviceStalled, e.Err} }

// ShortfallError is returned by Stream.Read on Linux when the device delivered
// markedly fewer frames than its sample rate implies for the time it ran, with no
// error of its own to show for it. There are two causes. Some
// period geometries make a driver's hardware pointer itself advance slower than
// real time, so the reader keeps up with a pointer that is already short and the
// kernel reports nothing. Or delivery stops for longer than the tolerance plus one
// buffer and goes on without an error. Overruns and suspends in between do not
// restart the check: it adds up the time the device ran and leaves out the time it
// was stopped, which includes a pause of the process (SIGSTOP, the freezer) that
// outlasts the buffer. It leaves out a run whose end is not known as well: one that
// ends in a read timeout, in an overrun the driver does not stamp, or in a suspend
// that follows an overrun. A device is not reported when every run ends like that
// or after one Read, or when every run is too short for it to fall behind by more
// than 10 to 15% of the run (the tolerance and a share of the buffer) plus one period
// plus the frames already waiting when the run began.
//
// Rate, PeriodFrames, Periods and BufferFrames are the negotiated values. Window
// is the run time that was judged, which can be spread over more wall-clock time:
// at least 2 s, and 20 times the buffer, so 10.8 s for a 540 ms buffer. Expected is
// the number of frames Window and Rate imply, and Delivered is the number of frames
// counted for it: those Read returned, and those still unread at an overrun or a
// suspend. Frames that already waited when a run began are among them, so it can be
// more than the device captured in Window. The check allows for a 10% tolerance,
// the frames that sit in the buffer, and one period for every overrun or suspend,
// and flags a stream only when it fell short by more than that.
//
// It unwraps to ErrDeviceStalled, so a caller that closes and reopens on a stall
// handles it unchanged. Reopening with a larger PeriodFrames or Periods than
// the negotiated values is the remedy when the device keeps producing it.
type ShortfallError struct {
	Rate         int
	Window       time.Duration
	Expected     int64
	Delivered    int64
	PeriodFrames int
	Periods      int
	BufferFrames int
}

func (e *ShortfallError) Error() string {
	return fmt.Sprintf("capture: device delivered %d of %d expected frames at %d Hz over %s (%d frames x %d periods, buffer %d frames)", e.Delivered, e.Expected, e.Rate, e.Window, e.PeriodFrames, e.Periods, e.BufferFrames)
}

// Unwrap reports ErrDeviceStalled, so errors.Is matches it.
func (e *ShortfallError) Unwrap() error { return ErrDeviceStalled }

// AmbiguousDeviceError reports a device id that matches more than one device
// present right now, which happens when two identical units report the same
// serial. Matches carries the PortID of each matching device (falling back to
// its current-boot "hw:card,device" address for a match that has no PortID), so
// the caller can act on the remedy directly. The entries follow the order
// Devices returns, which is by ascending card then device number, not lexical
// order. The library never picks one: opening a coin-flip device is the very
// failure a stable id exists to prevent. Resolve the ambiguity by passing one
// of the listed ids as Config.Device: a PortID pins the unit in that physical
// port and stays correct across reboots, while a fallback hw address identifies
// the unit only for the current boot and should not be persisted.
type AmbiguousDeviceError struct {
	ID      string
	Matches []string
}

func (e *AmbiguousDeviceError) Error() string {
	if len(e.Matches) == 0 {
		return fmt.Sprintf("capture: device id %q matches multiple devices; pin one of them", e.ID)
	}
	// Each match is quoted because every id form carries a comma before the
	// device number, so a bare comma-joined list cannot be split back apart by
	// eye or by a script.
	quoted := make([]string, 0, len(e.Matches))
	for _, m := range e.Matches {
		quoted = append(quoted, strconv.Quote(m))
	}
	// "a listed id" rather than "its PortID": a match whose port could not be
	// derived is listed by its hw address instead, which is not a PortID.
	return fmt.Sprintf("capture: device id %q matches %d devices (%s); pin one by a listed id", e.ID, len(e.Matches), strings.Join(quoted, ", "))
}

// BadRateError reports that the hardware does not support the exact requested
// sample rate; Min and Max bound the supported range when it can be determined.
// When it cannot (both are 0), Error() omits the range. It is returned instead of
// silently negotiating a different rate.
type BadRateError struct {
	Requested int
	Min       int
	Max       int
}

func (e *BadRateError) Error() string {
	if e.Min == 0 && e.Max == 0 {
		return fmt.Sprintf("capture: sample rate %d Hz not supported", e.Requested)
	}
	return fmt.Sprintf("capture: sample rate %d Hz not supported (hardware range %d..%d Hz)", e.Requested, e.Min, e.Max)
}

// BadFormatError reports that the device does not support the requested channel
// count / sample-format combination, distinct from an unsupported rate. Some
// devices (notably in Windows exclusive mode) accept only specific channel
// counts and bit depths; the library returns this rather than up/down-mixing or
// converting the sample format. Rate is the rate in play when the combination
// was rejected, or 0 when the rejection is rate-independent (e.g. a capability
// query that found the channel/format unsupported at any rate, or on Windows at any
// rate it asks for), in which case Error() omits the rate.
//
// MinChannels and MaxChannels are the channel counts the device accepts in
// Format, taken from the driver's HW_REFINE bounds. They are bounds only: a
// device that takes 1, 2 or 8 channels reports 1..8, and a count inside the
// range can still be refused. Both are 0 when the format is unsupported at any
// channel count, or when the backend cannot tell (Windows); Error() then omits
// the range.
type BadFormatError struct {
	Rate        int
	Channels    int
	Format      Format
	MinChannels int
	MaxChannels int
}

func (e *BadFormatError) Error() string {
	var msg string
	if e.Rate == 0 {
		msg = fmt.Sprintf("capture: format %d ch / %s not supported", e.Channels, e.Format)
	} else {
		msg = fmt.Sprintf("capture: format %d ch / %s @ %d Hz not supported", e.Channels, e.Format, e.Rate)
	}
	if e.MaxChannels > 0 {
		msg += fmt.Sprintf(" (device accepts %d..%d channels in %s)", e.MinChannels, e.MaxChannels, e.Format)
	}
	return msg
}

// GeometryError reports that the device refused every period size and count
// near the requested ones, at a rate, channel count and format that the device
// advertised. Rate, PeriodFrames and Periods are the values the commit was
// attempted with; when no nearby value could be pinned they are the requested
// ones after defaults and, on Linux, the geometry floor, except PeriodFrames,
// which keeps a period size already chosen when only the period count failed, and
// Periods, which is then the count computed from BufferFrames when that was set
// and needs more. Err is the driver's error (on Linux HW_PARAMS for a refused
// commit, HW_REFINE when no nearby value could be pinned).
//
// When Err is ENOMEM the buffer could not be allocated: a smaller one may work, and
// so may a retry, because other streams on the card can hold the memory.
//
// Some USB devices only reveal at the commit that they cannot deliver a rate they
// advertised, and then fail here rather than with *BadRateError. If trying other
// PeriodFrames, Periods and BufferFrames does not help, pick a rate from
// SupportedRatesVerified, which lists the rates that commit at the default
// geometry. The period count asked for is the larger of Periods and what
// BufferFrames needs, so a smaller buffer takes lowering both.
type GeometryError struct {
	Rate         int
	PeriodFrames int
	Periods      int
	Err          error
}

func (e *GeometryError) Error() string {
	return fmt.Sprintf("capture: device refused period geometry at %d Hz (%d frames x %d periods): %v", e.Rate, e.PeriodFrames, e.Periods, e.Err)
}

// Unwrap returns the driver's error so errors.Is can match its errno.
func (e *GeometryError) Unwrap() error { return e.Err }

// ConfigError reports an invalid field in a Config passed to Open, or an invalid
// channel count or format passed to a rate query.
type ConfigError struct {
	Field  string
	Reason string
}

// fieldFormat is the ConfigError.Field token for the sample format. It is named
// once because it is the only field reported from both the shared code and the
// per-platform Open paths, so the token cannot drift and stays a single literal.
const fieldFormat = "format"

func (e *ConfigError) Error() string {
	return fmt.Sprintf("capture: invalid config: %s: %s", e.Field, e.Reason)
}

// ControlNotFoundError reports a control element lookup that found nothing. For
// a lookup by id, ID is the element asked for (the kernel reports "no element
// with that id", or the name cannot belong to any element: over 44 bytes or
// containing a NUL). With Pattern set, the capture volume helper found no element
// matching its rule (an INTEGER mixer element, readable and writable and active,
// named "Capture Volume" or ending in " Capture Volume"). It unwraps to
// ErrControlNotFound. It is returned on Linux only.
type ControlNotFoundError struct {
	ID      ControlID
	Pattern bool
}

func (e *ControlNotFoundError) Error() string {
	if e.Pattern {
		return "capture: no capture volume control (want an active, readable and writable INTEGER mixer element named \"Capture Volume\" or ending in \" Capture Volume\")"
	}
	return fmt.Sprintf("capture: no such control %s", e.ID)
}

// Unwrap reports ErrControlNotFound, so errors.Is matches it.
func (e *ControlNotFoundError) Unwrap() error { return ErrControlNotFound }

// AmbiguousControlError reports that the capture volume helper found more than
// one element matching its rule (for example an HDA codec with several "Capture
// Volume" indices). The helper never picks one: pass one of Matches to Info, Get
// or Set.
type AmbiguousControlError struct {
	Matches []ControlID
}

func (e *AmbiguousControlError) Error() string {
	names := make([]string, 0, len(e.Matches))
	for _, m := range e.Matches {
		names = append(names, m.String())
	}
	return fmt.Sprintf("capture: %d controls match the capture volume rule (%s); pick one by id", len(e.Matches), strings.Join(names, ", "))
}

// Op values of ControlAccessError.
const (
	accessOpRead  = "read"
	accessOpWrite = "write"
)

// ControlAccessError reports that a control cannot be read or written: the
// element lacks the access bit or is inactive (checked before any write is
// issued), or the kernel refused with EPERM. Locked is set when a write was
// refused by the kernel although the element is writable, which means another
// application holds its write lock.
type ControlAccessError struct {
	ID     ControlID
	Op     string // "read" or "write"
	Locked bool
}

func (e *ControlAccessError) Error() string {
	if e.Locked {
		return fmt.Sprintf("capture: control %s: write lock held by another application", e.ID)
	}
	return fmt.Sprintf("capture: control %s: %s not permitted (access bits or inactive)", e.ID, e.Op)
}

// ControlValueError reports a value the library refused to write, or that the
// driver rejected. Values is what was asked for; Min, Max and Step describe the
// element where they apply. Apart from a driver rejection ("rejected by the
// driver", an EINVAL from the write) no ioctl was issued.
type ControlValueError struct {
	ID       ControlID
	Values   []int64
	Min, Max int64
	Step     int64
	Reason   string
}

// Error names the control, the values and the range only when they carry data:
// a percent rejected before any element is chosen has none of them.
func (e *ControlValueError) Error() string {
	msg := "capture:"
	if e.ID.Name != "" {
		msg += " control " + e.ID.String() + ":"
	}
	msg += " invalid value"
	if len(e.Values) > 0 {
		msg += fmt.Sprintf(" %v", e.Values)
	}
	msg += ": " + e.Reason
	if e.Min != 0 || e.Max != 0 || e.Step != 0 {
		msg += fmt.Sprintf(" (range %d..%d, step %d)", e.Min, e.Max, e.Step)
	}
	return msg
}
