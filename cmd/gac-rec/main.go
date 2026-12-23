//go:build linux || windows

// Command gac-rec is a spike/debug tool: it records a few seconds of audio from
// a capture device through go-audio-capture and writes a WAV file, printing the
// negotiated parameters, the xrun count and the frames lost to them (Linux) on
// exit. It exists to validate capture on real hardware (including high-rate
// ultrasonic mics), not as a supported end-user tool. It is cross-platform: the
// ALSA (Linux) and WASAPI (Windows) backends are selected by build tag, and only
// the default device string differs per platform (see defaultDevice).
package main

import (
	"encoding/binary"
	"flag"
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/tphakala/go-audio-capture"
)

func main() {
	device := flag.String("d", defaultDevice, "capture device id (Linux: a stable id from -list, or hw:card,device; Windows: WASAPI endpoint id, or empty/\"default\")")
	rate := flag.Int("r", 48000, "sample rate in Hz")
	channels := flag.Int("c", 1, "channel count")
	format := flag.String("f", "s16", "sample format: s16, s24_le, s24_3le, s32, or f32")
	dur := flag.Duration("t", 10*time.Second, "record duration")
	out := flag.String("o", "out.wav", "output WAV file")
	list := flag.Bool("list", false, "list capture devices and exit")
	periodFrames := flag.Int("p", 0, "period size in frames (0 = default, rate/50 on Linux); the device may adjust it; on Linux at least 1 ms")
	periods := flag.Int("n", 0, "periods per buffer (0 = default, 4 on Linux); the device may adjust it; on Linux at least 2, and raised to reach a 20 ms buffer")
	bufferFrames := flag.Int("b", 0, "smallest buffer wanted in frames (0 = whatever -p and -n give); on Linux more periods are used to reach it")
	rates := flag.Bool("rates", false, "print SupportedRates and SupportedRatesVerified for -d/-c/-f with elapsed time, then exit")
	controls := flag.Bool("controls", false, "list the hardware controls (mixer elements) of -d with their values and dB ranges, then exit (Linux)")
	setCtl := flag.String("set", "", "set a control of -d, as 'NAME[#INDEX]=V[,V...]' (raw values, one per channel), then print it and exit (Linux)")
	capVol := flag.Float64("capture-volume", 0, "set the capture volume of -d to this percent (0-100) of its raw range, then exit (Linux)")
	flag.Parse()
	// Visited flags, so an explicit "-capture-volume 0" or an empty "-set" is a
	// control command instead of falling through to recording.
	capVolSet, setCtlSet := false, false
	flag.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "capture-volume":
			capVolSet = true
		case "set":
			setCtlSet = true
		}
	})

	if *list {
		if err := listDevices(); err != nil {
			fatal(err)
		}
		return
	}
	switch {
	case *controls:
		if err := printControls(*device); err != nil {
			fatal(err)
		}
		return
	case setCtlSet:
		if err := setControl(*device, *setCtl); err != nil {
			fatal(err)
		}
		return
	case capVolSet:
		if err := setCaptureVolume(*device, *capVol); err != nil {
			fatal(err)
		}
		return
	}
	if *rates {
		if err := printRates(*device, *channels, *format); err != nil {
			fatal(err)
		}
		return
	}
	f, err := capture.ParseFormat(*format)
	if err != nil {
		fatal(err)
	}
	if err := record(capture.Config{
		Device: *device, Rate: *rate, Channels: *channels, Format: f,
		PeriodFrames: *periodFrames, Periods: *periods, BufferFrames: *bufferFrames,
	}, *dur, *out); err != nil {
		fatal(err)
	}
}

func listDevices() error {
	devs, err := capture.Devices()
	if err != nil {
		return err
	}
	// Every row has the same four tab-separated fields so the listing can be
	// cut or awk'd: id, current-boot address, notes, name. The address repeats
	// the id on Windows and on a Linux card sysfs could not identify; it is
	// printed anyway rather than left blank, so the column always means the
	// same thing.
	for i := range devs {
		d := &devs[i]
		fmt.Printf("%s\t%s\t%s\t%s\n", d.ID, d.HWAddr, listNotes(d), d.Name)
	}
	return nil
}

// listNotes flags the two cases a user has to act on. An unstable id is the
// current-boot address wearing the id's clothes: persisting it is exactly the
// bug stable ids exist to prevent, and nothing else in the row says so. A
// PortID that differs from the id is the escape hatch for two units reporting
// one serial, which is otherwise only discoverable by triggering the ambiguity
// error.
func listNotes(d *capture.DeviceInfo) string {
	var notes []string
	if !d.IDStable {
		notes = append(notes, "unstable, do not persist")
	}
	if d.PortID != "" && d.PortID != d.ID {
		notes = append(notes, "port="+d.PortID)
	}
	if len(notes) == 0 {
		return "-"
	}
	return strings.Join(notes, "; ")
}

// printRates prints what the refine-only and the committing rate queries report
// for one device/channels/format, with how long each took. A query error is
// printed rather than returned, so the other query still runs.
func printRates(device string, channels int, format string) error {
	f, err := capture.ParseFormat(format)
	if err != nil {
		return err
	}
	for _, q := range []struct {
		name string
		fn   func(string, int, capture.Format) (capture.RateSupport, error)
	}{
		{"SupportedRates", capture.SupportedRates},
		{"SupportedRatesVerified", capture.SupportedRatesVerified},
	} {
		start := time.Now()
		rs, qerr := q.fn(device, channels, f)
		elapsed := time.Since(start)
		if qerr != nil {
			fmt.Printf("%s: error: %v (%s)\n", q.name, qerr, elapsed)
			continue
		}
		fmt.Printf("%s: rates=%v range=[%d,%d] (%s)\n", q.name, rs.Rates, rs.Min, rs.Max, elapsed)
	}
	return nil
}

func record(cfg capture.Config, dur time.Duration, out string) error {
	f := cfg.Format
	s, err := capture.Open(cfg)
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()

	n := s.Negotiated()
	fmt.Fprintf(os.Stderr, "requested: period %d frames, %d periods, buffer at least %d frames (0 = default)\n",
		cfg.PeriodFrames, cfg.Periods, cfg.BufferFrames)
	fmt.Fprintf(os.Stderr, "negotiated: %d Hz, %d ch, %s, period %d frames, %d periods, buffer %d frames (%.0f ms)\n",
		n.Rate, n.Channels, n.Format, n.PeriodFrames, n.Periods, n.BufferFrames, 1000*float64(n.BufferFrames)/float64(n.Rate))
	if n.ValidBits != 0 {
		fmt.Fprintf(os.Stderr, "valid bits: %d\n", n.ValidBits)
	}

	w, err := os.Create(out) //nolint:gosec // path is an operator-supplied CLI flag
	if err != nil {
		return err
	}
	defer func() { _ = w.Close() }()

	frameBytes := n.Channels * f.BytesPerSample()
	wav, err := writeWAVHeader(w, n.Rate, n.Channels, f.BytesPerSample(), f.IsFloat())
	if err != nil {
		return err
	}

	if err := s.Start(); err != nil {
		return err
	}
	buf := make([]byte, n.PeriodFrames*frameBytes)
	start := time.Now()
	deadline := start.Add(dur)
	var dataBytes int64
	var maxQueued int
	for time.Now().Before(deadline) {
		frames, rerr := s.Read(buf)
		if rerr != nil {
			return rerr
		}
		maxQueued = max(maxQueued, s.QueuedFrames())
		wb := frames * frameBytes
		if f == capture.FormatS24LE {
			// ALSA S24_LE keeps the 24 valid bits in the low 3 bytes; a 32-bit WAV
			// player expects them left-aligned. Shift so the file plays correctly.
			leftAlignS24LE(buf[:wb])
		}
		if _, werr := w.Write(buf[:wb]); werr != nil {
			return werr
		}
		dataBytes += int64(wb)
	}
	wall := time.Since(start)
	if err := wav.patchSizes(w, dataBytes, frameBytes); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "wrote %d bytes to %s, xruns: %d\n", dataBytes, out, s.Xruns())
	// Real-time capture must produce audio duration ~= wall time. A ratio far
	// from 1.0 means the device or driver delivered fewer or more frames than its rate.
	if frameBytes > 0 && wall > 0 {
		totalFrames := dataBytes / int64(frameBytes)
		audioSec := float64(totalFrames) / float64(n.Rate)
		fmt.Fprintf(os.Stderr, "timing: %d frames = %.3fs audio in %.3fs wall (ratio %.3f; 1.000 == real-time)\n",
			totalFrames, audioSec, wall.Seconds(), audioSec/wall.Seconds())
		// With the frames lost to overruns added, the total should match wall time
		// again, short of what is still in the buffer, of what LostFrames can miss and
		// of an overrun that no Read has met yet, such as a pause that ran past -t.
		// After a system suspend it is higher: LostFrames includes the suspended time
		// and wall does not.
		if runtime.GOOS == "linux" { // LostFrames and QueuedFrames are always 0 elsewhere
			lost := s.LostFrames()
			accounted := float64(totalFrames+int64(lost)) / float64(n.Rate)
			fmt.Fprintf(os.Stderr, "lost: %d frames in %d xruns; delivered + lost = %.3fs (%+.1f ms against wall, which leaves out suspends)\n",
				lost, s.Xruns(), accounted, 1000*(accounted-wall.Seconds()))
			fmt.Fprintf(os.Stderr, "queue: at most %d frames (%.1f ms) left in the buffer when a Read returned\n",
				maxQueued, 1000*float64(maxQueued)/float64(n.Rate))
		}
	}
	return nil
}

// wavLayout records the header length and the byte offsets whose sizes are only
// known once recording ends, so patchSizes can fill them in. factSizeOff is 0
// when there is no fact chunk (integer PCM).
type wavLayout struct {
	headerLen   int64
	dataSizeOff int64 // offset of the data-chunk size field
	factSizeOff int64 // offset of the fact-chunk sample-count field, or 0
}

// writeWAVHeader writes the RIFF/WAVE header with placeholder sizes and reports
// where patchSizes must later fill them in. isFloat selects WAVE_FORMAT_IEEE_FLOAT
// (tag 3), which a reader needs to interpret f32 samples correctly. The WAV spec
// treats only integer PCM as the special case that may use a 16-byte fmt chunk;
// every non-PCM format must carry a cbSize field (an 18-byte fmt chunk) plus a
// fact chunk (sample-frame count). So the float header is fmt-18 + cbSize 0 + a
// fact chunk, and integer PCM (tag 1) stays the canonical 44-byte header.
func writeWAVHeader(w *os.File, rate, channels, bytesPerSample int, isFloat bool) (wavLayout, error) {
	blockAlign := channels * bytesPerSample
	byteRate := rate * blockAlign
	formatTag := uint16(1) // WAVE_FORMAT_PCM
	fmtSize := uint32(16)
	if isFloat {
		formatTag = 3 // WAVE_FORMAT_IEEE_FLOAT
		fmtSize = 18  // + cbSize, required for a non-PCM format
	}

	h := make([]byte, 0, 68)
	h = append(h, "RIFF"...)
	h = append(h, 0, 0, 0, 0) // [4:8] RIFF size, patched later
	h = append(h, "WAVE"...)
	h = append(h, "fmt "...)
	h = binary.LittleEndian.AppendUint32(h, fmtSize)
	h = binary.LittleEndian.AppendUint16(h, formatTag)
	h = binary.LittleEndian.AppendUint16(h, uint16(channels))
	h = binary.LittleEndian.AppendUint32(h, uint32(rate))
	h = binary.LittleEndian.AppendUint32(h, uint32(byteRate))
	h = binary.LittleEndian.AppendUint16(h, uint16(blockAlign))
	h = binary.LittleEndian.AppendUint16(h, uint16(bytesPerSample*8))
	if isFloat {
		h = binary.LittleEndian.AppendUint16(h, 0) // cbSize = 0 (no format extension)
	}

	var lay wavLayout
	if isFloat {
		h = append(h, "fact"...)
		h = binary.LittleEndian.AppendUint32(h, 4) // fact chunk size
		lay.factSizeOff = int64(len(h))
		h = append(h, 0, 0, 0, 0) // sample-frame count, patched later
	}
	h = append(h, "data"...)
	lay.dataSizeOff = int64(len(h))
	h = append(h, 0, 0, 0, 0) // data size, patched later
	lay.headerLen = int64(len(h))

	if _, err := w.Write(h); err != nil {
		return wavLayout{}, err
	}
	return lay, nil
}

// patchSizes fills in the RIFF, data, and (for float) fact sizes once dataBytes
// of samples have been written. frameBytes is the interleaved frame size, used to
// derive the fact chunk's sample-frame count.
func (lay wavLayout) patchSizes(w *os.File, dataBytes int64, frameBytes int) error {
	var buf [4]byte
	binary.LittleEndian.PutUint32(buf[:], uint32(lay.headerLen-8+dataBytes)) // RIFF size
	if _, err := w.WriteAt(buf[:], 4); err != nil {
		return err
	}
	binary.LittleEndian.PutUint32(buf[:], uint32(dataBytes))
	if _, err := w.WriteAt(buf[:], lay.dataSizeOff); err != nil {
		return err
	}
	if lay.factSizeOff != 0 && frameBytes > 0 {
		binary.LittleEndian.PutUint32(buf[:], uint32(dataBytes/int64(frameBytes)))
		if _, err := w.WriteAt(buf[:], lay.factSizeOff); err != nil {
			return err
		}
	}
	return nil
}

// leftAlignS24LE rewrites ALSA S24_LE samples in place for WAV output. Each
// sample is 24 valid bits in the low 3 bytes of a 4-byte little-endian word, with
// the top byte device-dependent (zero padding or sign extension). A 32-bit PCM
// WAV expects left-aligned samples, so shifting each word left by 8 bits moves the
// 24 bits (and the sign bit at bit 23) into the high 24 bits, discarding the
// device's padding byte. The result plays at the correct level and sign for both
// zero-padded and sign-extended devices. buf's length must be a multiple of 4.
func leftAlignS24LE(buf []byte) {
	for i := 0; i+4 <= len(buf); i += 4 {
		v := int32(binary.LittleEndian.Uint32(buf[i : i+4]))
		binary.LittleEndian.PutUint32(buf[i:i+4], uint32(v<<8))
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "gac-rec:", err)
	os.Exit(1)
}
