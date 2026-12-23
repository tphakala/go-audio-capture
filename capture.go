package capture

import (
	"fmt"
	"math"
)

// Format is a PCM sample format: signed 16-, 24-, or 32-bit little-endian
// integer, or 32-bit IEEE-754 little-endian float. As everywhere else in this
// library, the requested format is negotiated with the hardware exactly or Open
// fails; there is no silent sample-format conversion.
type Format int

const (
	// FormatS16LE is signed 16-bit little-endian integer PCM.
	FormatS16LE Format = iota + 1
	// FormatS32LE is signed 32-bit little-endian integer PCM. On Windows it also
	// opens endpoints that take only fewer valid bits in a 32-bit container, such as
	// 24; Negotiated.ValidBits reports how many.
	FormatS32LE
	// FormatF32LE is 32-bit IEEE-754 little-endian float PCM. It will be the
	// native capture format on the planned macOS CoreAudio backend, and is
	// accepted on Linux/Windows when the endpoint itself supports float (many do
	// not, in which case Open fails with a typed *BadFormatError rather than
	// converting, on both Linux and Windows).
	FormatF32LE
	// FormatS243LE is signed 24-bit little-endian integer PCM packed in 3 bytes
	// (ALSA SNDRV_PCM_FORMAT_S24_3LE, WASAPI 24-bit PCM), the native capture format
	// of USB Audio Class microphones that offer only 24-bit. Like every format here
	// it is passthrough: Read delivers the raw 3-byte little-endian samples and
	// Negotiated reports FormatS243LE; the library never widens or converts them.
	FormatS243LE
	// FormatS24LE is signed 24-bit little-endian integer PCM: 24 valid bits in the
	// low 3 bytes of a 4-byte little-endian word (ALSA SNDRV_PCM_FORMAT_S24_LE),
	// the 24-bit layout some PCI interfaces deliver.
	// BytesPerSample is 4, not 3: the sample occupies a full 32-bit word carrying
	// 24 valid bits. Because this is passthrough, the most significant byte is
	// whatever the device wrote there (zero padding on some devices, sign
	// extension on others), so a consumer must not assume the four bytes already
	// form a sign-extended int32. It is Linux-only: WASAPI has no such layout, it
	// puts the 24 bits in the high bytes, so the Windows backend rejects it with a
	// *ConfigError. Use FormatS32LE there for 24 bits in 32, or FormatS243LE for
	// packed samples. Read delivers the raw 4-byte words and Negotiated reports
	// FormatS24LE; the library never masks, shifts, or converts them.
	FormatS24LE
)

// BytesPerSample returns the size of one sample in bytes, or 0 for an unknown
// format.
func (f Format) BytesPerSample() int {
	switch f {
	case FormatS16LE:
		return 2
	case FormatS243LE:
		return 3
	case FormatS24LE, FormatS32LE, FormatF32LE:
		return 4
	default:
		return 0
	}
}

// IsFloat reports whether the format holds IEEE-754 floating-point samples
// rather than signed integers.
func (f Format) IsFloat() bool { return f == FormatF32LE }

// String returns the short format token (matching the gac-rec -f flag).
func (f Format) String() string {
	switch f {
	case FormatS16LE:
		return "s16"
	case FormatS24LE:
		return "s24_le"
	case FormatS243LE:
		return "s24_3le"
	case FormatS32LE:
		return "s32"
	case FormatF32LE:
		return "f32"
	default:
		return "unknown"
	}
}

// ParseFormat maps a short format token ("s16", "s24_le", "s24_3le", "s32",
// "f32") to a Format. It is the inverse of Format.String and returns a
// *ConfigError for an unknown token.
func ParseFormat(s string) (Format, error) {
	switch s {
	case "s16":
		return FormatS16LE, nil
	case "s24_le":
		return FormatS24LE, nil
	case "s24_3le":
		return FormatS243LE, nil
	case "s32":
		return FormatS32LE, nil
	case "f32":
		return FormatF32LE, nil
	default:
		return 0, &ConfigError{Field: fieldFormat, Reason: fmt.Sprintf("unknown format %q (want s16, s24_le, s24_3le, s32, or f32)", s)}
	}
}

// DeviceInfo identifies a capture-capable PCM device.
//
// ID is a stable, platform-specific identifier that Config.Device accepts
// directly, and it is the field to persist. When IDStable is true it survives a
// reboot, a replug, and another device being added or removed; when IDStable is
// false it is only a current-boot address that must not be persisted (see the
// fallback below). On Windows it is the WASAPI endpoint-id string. On Linux it
// is derived from sysfs and takes one of three forms:
//
//	usb:<vid>:<pid>:s=<serial>:if=<n>,<dev>          USB card with a serial
//	usb:<vid>:<pid>:p=<controller>-<devpath>:if=<n>,<dev>  USB card without one
//	hw:CARD=<card id>,DEV=<dev>                      non-USB card (alsa-lib syntax)
//
// The serial form names the unit and follows it to any port. The port form names
// the physical port, so it changes if a serial-less device is moved to a
// different port (a move a serial-bearing device rides out on its serial form).
// Bytes outside [A-Za-z0-9._-] are percent-escaped in both the serial and the
// port value; the port keeps ':' raw so a PCI controller address stays readable.
//
// ID falls back to the current-boot "hw:card,device" string with IDStable false
// whenever no stable form can be built: sysfs cannot be read (a container with a
// partial /sys), or a USB card reports no serial and no derivable port, or a
// non-USB card has no kernel card id. Such an ID must not be persisted, because
// the card index follows kernel probe order and changes across reboots and
// replugs.
//
// HWAddr is the device's current-boot address, for display, logs, and passing
// to other tools: on Linux the "hw:card,device" string that arecord takes, on
// Windows the endpoint id (the same value as ID, since Windows has no separate
// unstable address). On Linux it is not stable across reboots or replugs and
// must not be persisted; persist ID instead.
//
// PortID is the port-form id for a USB card whose physical port could be
// derived, and empty otherwise (a non-USB card, or a USB card with no derivable
// port). It names the physical port rather than the unit, so use it to pin one
// of two units that report the same serial, which ID cannot distinguish.
//
// CardID is the kernel card id ("Loopback", "AMS24"), empty for a card with no
// kernel id or whose sysfs could not be read. USB carries the USB identity of a
// USB card and is the zero value otherwise; IsUSB reports which. It is a value
// rather than a pointer so that DeviceInfo stays comparable with ==, which
// compares two pointers by address and would report two reads of the same device
// as different.
//
// Card, Device, CardID, PortID, and USB are populated on Linux only.
type DeviceInfo struct {
	ID       string
	Card     int
	Device   int
	Name     string
	HWAddr   string
	IDStable bool
	PortID   string
	CardID   string
	USB      USBInfo
}

// IsUSB reports whether the device sits behind USB, in which case USB carries at
// least its vendor and product; USB.Serial and USB.Port are filled in when the
// device reports them, but either can be empty.
//
//nolint:gocritic // hugeParam: a value receiver keeps IsUSB callable on a non-addressable DeviceInfo, such as a map element.
func (d DeviceInfo) IsUSB() bool { return d.USB.VendorID != "" }

// USBInfo is the USB identity behind a Linux capture card, as read from sysfs.
// VendorID and ProductID are the four-digit lowercase hex idVendor and
// idProduct. Serial is the device serial, empty when the device reports none.
// Port is "<controller>-<devpath>", the physical attachment point: the host
// controller's device name (a PCI address such as "0000:00:14.0", or a platform
// name) joined to the USB devpath ("3", "1.4.2"). The USB bus number is
// deliberately not used, because bus numbers follow controller probe order.
// Interface is the bInterfaceNumber of the audio function, which distinguishes
// the functions of a composite device.
type USBInfo struct {
	VendorID  string
	ProductID string
	Serial    string
	Port      string
	Interface int
}

// RateSupport reports which sample rates a device accepts for a given channel
// count and format, as discovered by SupportedRates. Rates lists the accepted
// standard rates in ascending order, and on Windows also the rate of the endpoint's
// default format, which is the only one of some devices and need not be standard. On
// Linux Min and Max bound the raw hardware rate window (from a single HW_REFINE):
// for a device with continuous rate support they describe the whole range, so a
// caller may pick a value not in Rates that still falls within [Min, Max]. On
// Windows they are the lowest and highest rate in Rates: a rate between them that is
// not listed was refused or not asked for.
type RateSupport struct {
	Rates    []int
	Min, Max int
}

// Config requests a capture configuration. Rate is honored exactly or Open fails
// with *BadRateError: there is no silent resampling.
//
// PeriodFrames, Periods and BufferFrames set the driver's buffer. It goes on filling
// while the reader is held up, so it decides how long a CPU spike may last before audio
// is lost, and how much memory the driver takes. It does not delay the audio: Read
// returns about once a period. With Periods and BufferFrames both zero, Open asks for 2
// s, or as much as the device takes. PeriodFrames zero is a 20 ms period (Rate/50) on
// Linux and the endpoint's own on Windows, mostly 10 ms. A Windows driver that refuses
// a long buffer at its own period (USB Audio 1.0) gets one of 40 ms.
//
// All three are targets: the device may adjust the period size and count to the
// nearest values it accepts (some drivers need the period in whole multiples of a block
// size), Negotiated reports what it granted, and Open fails with *GeometryError when
// nothing near them works. Before negotiating, a period below 1 ms is raised to 1 ms,
// and on Windows to the endpoint's minimum; at least 2 periods are asked for, and a
// buffer below 20 ms is raised to 20 ms: smaller periods and buffers can capture fewer
// frames than real time without any overrun, and with one period the buffer is full
// every time the reader wakes. The device may still grant less than the raised values.
//
// BufferFrames asks for a buffer of at least that many frames. A driver that
// grants a shorter period than requested shortens the buffer with it; with
// BufferFrames set, Open uses as many periods as the granted period size needs to
// reach it, and never asks for fewer than Periods. When the device allows no more, Open
// succeeds with the largest buffer it takes; on Windows Open asks for 2 s at most. On
// Linux the kernel can still fail to allocate the buffer: a default one is then halved,
// down to 4 periods, and one set here is a *GeometryError.
//
// A negative PeriodFrames, Periods or BufferFrames, or one above 2147483647, is a
// *ConfigError. So is a Rate or Channels above that on Linux, and on Windows one that
// does not fit the WASAPI format header: at most 65535 bytes per frame and 4294967295
// bytes per second.
type Config struct {
	// Device names the capture device. On Linux it accepts a DeviceInfo.ID in
	// any of its stable forms ("usb:...", "hw:CARD=name,DEV=0"), which is what a
	// caller should persist, and also the current-boot "hw:card,device" (or
	// "card,device", or "hw:card") for interactive use. A stable id is resolved
	// to a card index on every call, so it follows the hardware across reboots
	// and replugs. On Windows it is the WASAPI endpoint id, or ""/"default".
	Device       string
	Rate         int // requested sample rate in Hz
	Channels     int // channel count the device captures; never up- or down-mixed
	Format       Format
	PeriodFrames int // frames per period, at least 1 ms; 0 => Rate/50 (20 ms) on Linux, the endpoint's own on Windows
	Periods      int // fewest periods in the buffer, at least 2; 0 => as many as BufferFrames or the 2 s default need (at least 4 on Linux)
	BufferFrames int // smallest buffer wanted in frames, at least 20 ms; 0 => PeriodFrames x Periods, or 2 s when Periods is 0 too
}

// Negotiated is the configuration the hardware agreed to. Its Config can be passed
// to Open again.
type Negotiated struct {
	Config
	// ValidBits is how many bits of each sample the driver accepted as audio,
	// counted from the most significant one. On Windows an s32 stream reports 24
	// when the driver refuses 32 and takes 24. The bits below are passed through as
	// delivered. 0 means not known: Linux always reports 0, because for USB and HDA
	// devices the kernel gives the width of the format, not of the converter.
	ValidBits int
}

// minPeriods is the smallest period count Open asks for.
const minPeriods = 2

// bufferFloor returns the 20 ms buffer floor in frames: ceil(rate/50).
func bufferFloor(rate int) int { return 1 + (rate-1)/50 }

// minBuffer returns the smallest buffer to ask the device for, in frames, and
// whether that is the default. The default is 2 s, whatever the period is: the
// driver's buffer is the only part of a capture that runs on while the reader waits
// for a CPU or for the Go scheduler, which can take over a second on a busy
// machine. 0 means that Periods alone sets the buffer.
func (c *Config) minBuffer() (frames int, byDefault bool) {
	switch {
	case c.BufferFrames > 0:
		return max(c.BufferFrames, bufferFloor(c.Rate)), false
	case c.Periods > 0:
		return 0, false
	default:
		return 2 * min(c.Rate, math.MaxInt32/2), true // no overflow in a 32-bit int
	}
}

// checkGeometry rejects a negative period or buffer field, and one that does not fit
// the 32-bit kernel fields. Zero means the default.
func (c *Config) checkGeometry() error {
	for _, f := range [...]struct {
		name string
		v    int
	}{
		{"periodFrames", c.PeriodFrames},
		{"periods", c.Periods},
		{"bufferFrames", c.BufferFrames},
	} {
		if f.v < 0 {
			return &ConfigError{Field: f.name, Reason: "must not be negative"}
		}
		if err := checkMax(f.name, f.v, math.MaxInt32); err != nil {
			return err
		}
	}
	return nil
}

// checkMax rejects a stream parameter above limit, the largest value that fits
// the kernel or WASAPI field it ends up in: narrowed unchecked, a rate of
// 2^32+48000 would become 48000 and open at a rate nobody asked for.
func checkMax(field string, v, limit int) error {
	if v > limit {
		return &ConfigError{Field: field, Reason: fmt.Sprintf("must be at most %d", limit)}
	}
	return nil
}
