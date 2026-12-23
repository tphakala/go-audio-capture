//go:build windows && (amd64 || arm64)

package wasapi

import (
	"slices"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ksSubtypePCM is KSDATAFORMAT_SUBTYPE_PCM (signed integer samples).
var ksSubtypePCM = windows.GUID{Data1: 0x00000001, Data2: 0x0000, Data3: 0x0010, Data4: [8]byte{0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71}}

// ksSubtypeIEEEFloat is KSDATAFORMAT_SUBTYPE_IEEE_FLOAT (32-bit float samples).
// Like the integer subtype it names an exact endpoint format: it is only ever
// requested when the caller explicitly asks for float, never as a fallback the
// mixer could convert to (the no-silent-conversion policy).
var ksSubtypeIEEEFloat = windows.GUID{Data1: 0x00000003, Data2: 0x0000, Data3: 0x0010, Data4: [8]byte{0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71}}

// SampleFormat is the exclusive-mode sample format requested from the endpoint.
// It pairs a bit depth with a KSDATAFORMAT subtype so the two can never drift
// apart (e.g. "float" with a 16-bit depth). The public capture.Format maps onto
// it in stream_windows.go.
type SampleFormat int

const (
	SampleS16 SampleFormat = iota // signed 16-bit integer
	SampleS32                     // signed 32-bit integer
	SampleF32                     // 32-bit IEEE-754 float
	SampleS24                     // signed 24-bit integer packed in 3 bytes
)

// Bits returns the container width in bits (wBitsPerSample), which sizes a frame,
// or 0 for an unknown format.
func (sf SampleFormat) Bits() int {
	switch sf {
	case SampleS16:
		return 16
	case SampleS24:
		return 24
	case SampleS32, SampleF32:
		return 32
	default:
		return 0
	}
}

// subtype returns the WAVEFORMATEXTENSIBLE SubFormat GUID for the sample kind.
func (sf SampleFormat) subtype() windows.GUID {
	if sf == SampleF32 {
		return ksSubtypeIEEEFloat
	}
	return ksSubtypePCM
}

// validBits lists the valid-bit widths (wValidBitsPerSample) to try in the
// container of sf, the most bits first.
func (sf SampleFormat) validBits() []int {
	switch sf {
	case SampleS24:
		return []int{24, 20}
	case SampleS32:
		return []int{32, 24, 20}
	default:
		return []int{sf.Bits()}
	}
}

// String returns the short token matching the public Format.
func (sf SampleFormat) String() string {
	switch sf {
	case SampleS16:
		return "s16"
	case SampleS24:
		return "s24_3le"
	case SampleS32:
		return "s32"
	case SampleF32:
		return "f32"
	default:
		return "unknown"
	}
}

const (
	wfTagPCM        = 0x1    // WAVE_FORMAT_PCM
	wfTagExtensible = 0xFFFE // WAVE_FORMAT_EXTENSIBLE

	// Channel masks (dwChannelMask). speakerDirectOut assigns no speaker positions
	// to the channels.
	speakerDirectOut = 0x0
	speakerMono      = 0x4   // FRONT_CENTER
	speakerStereo    = 0x3   // FRONT_LEFT | FRONT_RIGHT
	speakerQuad      = 0x33  // front and back pairs
	speaker5_1Side   = 0x60F // KSAUDIO_SPEAKER_5POINT1_SURROUND
	speaker7_1Side   = 0x63F // KSAUDIO_SPEAKER_7POINT1_SURROUND

	// speakerPositions is how many speaker positions a mask can name.
	speakerPositions = 18

	bufferFlagsDataDiscontinuity = 0x1 // AUDCLNT_BUFFERFLAGS_DATA_DISCONTINUITY
	bufferFlagsSilent            = 0x2 // AUDCLNT_BUFFERFLAGS_SILENT
)

// waveFormatExtensible is the FLAT WAVEFORMATEXTENSIBLE layout (exactly 40
// bytes, matching the C ABI). It must NOT embed a separate WAVEFORMATEX struct:
// the uint32 fields give that one 4-byte alignment, so Go would pad it 18->20
// bytes and shift wValidBitsPerSample/dwChannelMask/subFormat by two, producing a
// malformed format the driver rejects with AUDCLNT_E_UNSUPPORTED_FORMAT.
// Flattening keeps the exact C offsets: validBits@18, channelMask@20,
// subFormat@24.
type waveFormatExtensible struct {
	wFormatTag          uint16
	nChannels           uint16
	nSamplesPerSec      uint32
	nAvgBytesPerSec     uint32
	nBlockAlign         uint16
	wBitsPerSample      uint16
	cbSize              uint16
	wValidBitsPerSample uint16
	dwChannelMask       uint32
	subFormat           windows.GUID
}

// waveFormatExSize is the size of a WAVEFORMATEX, the first fields of
// waveFormatExtensible up to and including cbSize.
const waveFormatExSize = 18

// Compile-time guard: the two struct sizes are load-bearing for the ABI. If
// either drifts, one of these declarations becomes a negative array length or a
// non-constant index and the package fails to compile.
const (
	_ = 40 - unsafe.Sizeof(waveFormatExtensible{})
	_ = unsafe.Sizeof(waveFormatExtensible{}) - 40
)

// layout is one way to spell a requested format in the header. Drivers check
// all of it, but it does not change the rate, channel count or container.
type layout struct {
	validBits int
	mask      uint32
	plain     bool // WAVEFORMATEX instead of WAVEFORMATEXTENSIBLE
}

// channelMasks lists the channel masks to try for a channel count. Above two
// channels an endpoint takes only the mask it declares: speakerDirectOut when it
// declares no speaker positions, otherwise usually the first positions in order.
// usbaudio.sys turns the 5.1 config 0x3F of a USB descriptor into speaker5_1Side.
// These common masks are listed because the default format shows the endpoint's
// mask only while its channel count is the requested one.
func channelMasks(channels int) []uint32 {
	switch channels {
	case 1:
		return []uint32{speakerMono}
	case 2:
		return []uint32{speakerStereo}
	}
	masks := []uint32{speakerDirectOut}
	if channels <= speakerPositions {
		masks = append(masks, 1<<channels-1)
	}
	switch channels {
	case 4:
		masks = append(masks, speakerQuad)
	case 6:
		masks = append(masks, speaker5_1Side)
	case 8:
		masks = append(masks, speaker7_1Side)
	}
	return masks
}

// combine pairs every valid-bit width with every mask, all masks of a width before
// the next width.
func combine(widths []int, masks []uint32) []layout {
	layouts := make([]layout, 0, len(widths)*len(masks))
	for _, w := range widths {
		for _, m := range masks {
			layouts = append(layouts, layout{validBits: w, mask: m})
		}
	}
	return layouts
}

// usualLayouts lists the spellings to try first, the most valid bits first.
func usualLayouts(channels int, sf SampleFormat) []layout {
	return combine(sf.validBits(), channelMasks(channels))
}

// extraLayouts lists the spellings to try once the endpoint refused the usual
// ones: those that take the valid bits or the mask from raw, the endpoint's
// default format, and then the plain header, which some drivers for one or two
// channels need. raw is a user setting, so its layouts come after the usual ones:
// an endpoint that takes a usual layout opens the same whatever it is set to.
func extraLayouts(channels int, sf SampleFormat, usual []layout, raw []byte) []layout {
	def := parseDeviceFormat(raw)
	widths, masks := sf.validBits(), channelMasks(channels)
	valid := def.wValidBitsPerSample
	if def.wBitsPerSample == uint16(sf.Bits()) && def.subFormat == sf.subtype() && valid > 0 && valid < def.wBitsPerSample {
		widths = append(widths, int(valid))
	}
	if int(def.nChannels) == channels {
		masks = append(masks, def.dwChannelMask)
	}
	var extra []layout
	for _, l := range combine(widths, masks) {
		if !slices.Contains(usual, l) && !slices.Contains(extra, l) {
			extra = append(extra, l)
		}
	}
	if sf == SampleS16 && channels <= 2 {
		plain := usual[0]
		plain.plain = true
		extra = append(extra, plain)
	}
	return extra
}

// rawHeader returns the header in b, the value of PKEY_AudioEngine_DeviceFormat,
// or nil when b is shorter than a WAVEFORMATEX. What b lacks is zero.
func rawHeader(b []byte) *waveFormatExtensible {
	if len(b) < waveFormatExSize {
		return nil
	}
	f := new(waveFormatExtensible)
	copy(unsafe.Slice((*byte)(unsafe.Pointer(f)), unsafe.Sizeof(*f)), b)
	return f
}

// passableHeader returns the header in b like rawHeader, or nil as well when its
// cbSize would make the driver read past the struct.
func passableHeader(b []byte) *waveFormatExtensible {
	f := rawHeader(b)
	if f == nil || waveFormatExSize+uintptr(f.cbSize) > unsafe.Sizeof(*f) {
		return nil
	}
	return f
}

// parseDeviceFormat reads the header in b, the value of PKEY_AudioEngine_DeviceFormat.
// It returns the zero value unless b holds a whole WAVEFORMATEXTENSIBLE: a plain
// WAVEFORMATEX has neither a mask nor separate valid bits to offer.
func parseDeviceFormat(b []byte) waveFormatExtensible {
	f := rawHeader(b)
	if f == nil || len(b) < int(unsafe.Sizeof(*f)) || f.wFormatTag != wfTagExtensible {
		return waveFormatExtensible{}
	}
	return *f
}

// pcmFormat builds the header for the exact rate, channel count and sample format,
// spelled as l says. The subtype (integer PCM or IEEE float) comes straight from
// sf, so the endpoint is asked for that format exactly, with no conversion allowed.
func pcmFormat(rate, channels int, sf SampleFormat, l layout) *waveFormatExtensible {
	bits := sf.Bits()
	block := channels * (bits / 8)
	f := &waveFormatExtensible{
		wFormatTag:          wfTagExtensible,
		nChannels:           uint16(channels),
		nSamplesPerSec:      uint32(rate),
		nAvgBytesPerSec:     uint32(rate * block),
		nBlockAlign:         uint16(block),
		wBitsPerSample:      uint16(bits),
		cbSize:              22, // sizeof(WAVEFORMATEXTENSIBLE) - sizeof(WAVEFORMATEX)
		wValidBitsPerSample: uint16(l.validBits),
		dwChannelMask:       l.mask,
		subFormat:           sf.subtype(),
	}
	if l.plain {
		// With cbSize 0 the header ends after 18 bytes, so the driver does not read
		// the fields behind them.
		f.wFormatTag, f.cbSize = wfTagPCM, 0
	}
	return f
}

// Negotiated reports the configuration the endpoint accepted. With no hidden
// conversion layer these values are exactly what Read delivers. It mirrors
// internal/alsa.Negotiated.
type Negotiated struct {
	Rate         int
	Channels     int
	Bits         int // container width, which sizes a frame
	ValidBits    int // valid bits of the accepted header, from the top of the container
	PeriodFrames int
	Periods      int
	BufferFrames int
}

// blockAlign is the size of one interleaved frame in bytes.
func (n Negotiated) blockAlign() int { return n.Channels * (n.Bits / 8) }
