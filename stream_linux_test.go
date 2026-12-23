//go:build linux

package capture

import (
	"cmp"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tphakala/go-audio-capture/internal/alsa"
)

// hwAddrCard0 and hwAddrCard1 are current-boot hw addresses, not stable ids:
// the whole point of this change is that "hw:1,0" is a DeviceInfo.HWAddr, and a
// device's ID is the sysfs-derived stable form instead. They are reused across
// the Linux tests in several files (stream, devices, deviceid, and the alloc
// test).
const (
	hwAddrCard0 = "hw:0,0"
	hwAddrCard1 = "hw:1,0"
	hwAddrCard2 = "hw:2,0"
)

func TestResolveDeviceNumeric(t *testing.T) {
	// The backward-compatibility promise for every id persisted under v0.5.x: a
	// numeric id must resolve, and open, WITHOUT consulting /proc or /sys at all,
	// so it keeps working on a system where neither can be read. Point both roots
	// at paths that do not exist; if resolution ever starts enumerating for a
	// numeric id, these cases fail (the reads error) instead of silently
	// regressing. setRoots mutates package vars, so no t.Parallel here.
	tmp := t.TempDir()
	setRoots(t, filepath.Join(tmp, "no-proc"), filepath.Join(tmp, "no-sys"))

	tests := []struct {
		in        string
		card, dev int
		wantErr   bool
	}{
		{hwAddrCard1, 1, 0, false},
		{"1,0", 1, 0, false},
		{"hw:1", 1, 0, false},
		{"hw:0,3", 0, 3, false},
		{"  hw:2,1 ", 2, 1, false},
		{"", 0, 0, true},
		{"hw:", 0, 0, true},
		{"x,y", 0, 0, true},
		{"hw:1,x", 0, 0, true},
		{"-1,0", 0, 0, true},
	}
	for _, tt := range tests {
		r, err := resolveForOpen(tt.in)
		if tt.wantErr {
			if bde, ok := errors.AsType[*BadDeviceError](err); !ok {
				t.Errorf("resolveForOpen(%q) err = %v, want *BadDeviceError", tt.in, err)
			} else if bde.Err == nil {
				t.Errorf("resolveForOpen(%q): BadDeviceError.Err is nil, want a threaded reason", tt.in)
			}
			continue
		}
		if err != nil || r.card != tt.card || r.device != tt.dev {
			t.Errorf("resolveForOpen(%q) = (%d,%d,%v), want (%d,%d,nil)", tt.in, r.card, r.device, err, tt.card, tt.dev)
		}
		if r.verifyID != "" {
			t.Errorf("resolveForOpen(%q) verifyID = %q, want empty for a numeric id", tt.in, r.verifyID)
		}
	}

	// A numeric id must also OPEN on such a system: verifyID is empty, so the
	// post-open identity check reads nothing from sysfs either.
	defer swapOpenPCM(&fakePCM{readFn: func() (int, error) { return 0, nil }})()
	s, err := Open(Config{Device: hwAddrCard1, Rate: 48000, Channels: 1, Format: FormatS16LE})
	if err != nil {
		t.Fatalf("Open(%q) with unreadable /proc and /sys: %v", hwAddrCard1, err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// fakePCM implements the pcm seam so Open/Read/Close are testable with no
// hardware.
type fakePCM struct {
	negErr     error // when set, Negotiate returns it
	grants     int   // the period Negotiate grants; 0 is the one asked for
	startErr   error // when set, Start returns it
	readFn     func() (int, error)
	recoverFn  func(error) error // overrides Recover when set
	recovered  int
	block      chan struct{} // closed by Close to unblock a parked ReadI
	closeCalls int
	probeFn    func() error // result of Probe when set; nil means the device answers
	probes     int
	statuses   int   // Status calls
	avail      int64 // the unread count Status reports

	gotPeriodFrames, gotPeriods, gotMinBuffer int // the geometry Negotiate was asked for
	gotBuffer                                 int // and the buffer it granted, in frames
}

func (f *fakePCM) Negotiate(rate, channels int, format uint32, periodFrames, periods, minBufferFrames int) (alsa.Negotiated, error) {
	f.gotPeriodFrames, f.gotPeriods, f.gotMinBuffer = periodFrames, periods, minBufferFrames
	if f.negErr != nil {
		return alsa.Negotiated{}, f.negErr
	}
	periodFrames = cmp.Or(f.grants, periodFrames)
	periods = max(periods, (minBufferFrames+periodFrames-1)/periodFrames)
	f.gotBuffer = periodFrames * periods
	return alsa.Negotiated{
		Rate: rate, Channels: channels, Format: format,
		PeriodFrames: periodFrames, Periods: periods, BufferFrames: f.gotBuffer,
	}, nil
}
func (f *fakePCM) Start() error                       { return f.startErr }
func (f *fakePCM) ReadI(_ []byte, _ int) (int, error) { return f.readFn() }
func (f *fakePCM) Recover(err error) error {
	if f.recoverFn != nil {
		return f.recoverFn(err)
	}
	if errors.Is(err, unix.EPIPE) {
		f.recovered++
		return nil
	}
	return err
}
func (f *fakePCM) Status() (alsa.Status, error) {
	f.statuses++
	return alsa.Status{Running: true, Avail: f.avail}, nil
}

func (f *fakePCM) Probe() error {
	f.probes++
	if f.probeFn != nil {
		return f.probeFn()
	}
	return nil
}
func (f *fakePCM) Close() error {
	f.closeCalls++
	if f.block != nil {
		close(f.block)
	}
	return nil
}

func swapOpenPCM(p pcm) func() {
	prev := openPCM
	openPCM = func(_, _ int) (pcm, error) { return p, nil }
	return func() { openPCM = prev }
}

// withOpenPCM swaps the openPCM seam for the duration of one test, mirroring
// withOpenRatePCM for the sibling ratePCM seam. It suits a test that needs the
// card and device arguments (to drive an identity swap in the open window),
// where swapOpenPCM's argument-ignoring fake does not.
func withOpenPCM(t *testing.T, fn func(card, device int) (pcm, error)) {
	t.Helper()
	prev := openPCM
	openPCM = fn
	t.Cleanup(func() { openPCM = prev })
}

// swapOpenPCMError makes openPCM itself fail (device absent, removed, or busy at
// open time), exercising the open-failure arm of Open that a fake pcm cannot.
func swapOpenPCMError(err error) func() {
	prev := openPCM
	openPCM = func(_, _ int) (pcm, error) { return nil, err }
	return func() { openPCM = prev }
}

func TestOpenReportsNegotiated(t *testing.T) {
	defer swapOpenPCM(&fakePCM{readFn: func() (int, error) { return 0, nil }})()
	s, err := Open(Config{Device: "hw:2,1", Rate: 48000, Channels: 2, Format: FormatS16LE})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	got := s.Negotiated()
	// The defaults: 20 ms periods and 2 s of them.
	if got.Rate != 48000 || got.Channels != 2 || got.PeriodFrames != 960 || got.Periods != 100 || got.BufferFrames != 96000 {
		t.Errorf("Negotiated = %+v, want rate 48000, ch 2, period 960, periods 100, buffer 96000", got)
	}
	if got.Format != FormatS16LE {
		t.Errorf("Negotiated.Format = %v, want s16", got.Format)
	}
}

func TestAlsaFormat(t *testing.T) {
	tests := []struct {
		f       Format
		want    uint32
		wantErr bool
	}{
		{FormatS16LE, alsa.FormatS16LE, false},
		{FormatS24LE, alsa.FormatS24LE, false},
		{FormatS243LE, alsa.FormatS243LE, false},
		{FormatS32LE, alsa.FormatS32LE, false},
		{FormatF32LE, alsa.FormatFloatLE, false},
		{Format(99), 0, true},
	}
	for _, tt := range tests {
		got, err := alsaFormat(tt.f)
		if tt.wantErr {
			if err == nil {
				t.Errorf("alsaFormat(%v) err = nil, want error", tt.f)
			}
			continue
		}
		if err != nil || got != tt.want {
			t.Errorf("alsaFormat(%v) = (%d, %v), want (%d, nil)", tt.f, got, err, tt.want)
		}
	}
}

// TestOpenFloat32Negotiated confirms Open accepts FormatF32LE end to end: it must
// not error (which exercises alsaFormat's F32LE arm; a missing arm fails Open),
// and the negotiated config echoes f32 at 4 bytes per sample.
func TestOpenFloat32Negotiated(t *testing.T) {
	defer swapOpenPCM(&fakePCM{readFn: func() (int, error) { return 0, nil }})()
	s, err := Open(Config{Device: hwAddrCard1, Rate: 48000, Channels: 1, Format: FormatF32LE})
	if err != nil {
		t.Fatalf("Open f32: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	if got := s.Negotiated().Format; got != FormatF32LE {
		t.Errorf("Negotiated.Format = %v, want f32", got)
	}
	if got := s.Negotiated().Format.BytesPerSample(); got != 4 {
		t.Errorf("f32 BytesPerSample = %d, want 4", got)
	}
}

// TestOpenS24Negotiated confirms Open accepts both 24-bit formats end to end: it
// must not error (which exercises alsaFormat's S24_LE and S24_3LE arms; a missing
// arm fails Open), and the negotiated config echoes the requested format at its
// distinct byte width (S24_3LE is 3 bytes packed, S24_LE is 4 bytes 24-in-32).
func TestOpenS24Negotiated(t *testing.T) {
	tests := []struct {
		format    Format
		wantBytes int
	}{
		{FormatS243LE, 3},
		{FormatS24LE, 4},
	}
	for _, tt := range tests {
		t.Run(tt.format.String(), func(t *testing.T) {
			defer swapOpenPCM(&fakePCM{readFn: func() (int, error) { return 0, nil }})()
			s, err := Open(Config{Device: hwAddrCard1, Rate: 48000, Channels: 1, Format: tt.format})
			if err != nil {
				t.Fatalf("Open %s: %v", tt.format, err)
			}
			defer func() {
				if err := s.Close(); err != nil {
					t.Errorf("Close: %v", err)
				}
			}()
			if got := s.Negotiated().Format; got != tt.format {
				t.Errorf("Negotiated.Format = %v, want %v", got, tt.format)
			}
			if got := s.Negotiated().Format.BytesPerSample(); got != tt.wantBytes {
				t.Errorf("%s BytesPerSample = %d, want %d", tt.format, got, tt.wantBytes)
			}
		})
	}
}

func TestReadRecoversXrun(t *testing.T) {
	calls := 0
	f := &fakePCM{readFn: func() (int, error) {
		calls++
		if calls == 1 {
			return 0, unix.EPIPE // first read overruns
		}
		return 480, nil // retry succeeds
	}}
	defer swapOpenPCM(f)()
	s, err := Open(Config{Device: hwAddrCard1, Rate: 48000, Channels: 1, Format: FormatS16LE})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	n, err := s.Read(make([]byte, 480*2))
	if err != nil || n != 480 {
		t.Fatalf("Read = %d, %v; want 480, nil", n, err)
	}
	if s.Xruns() != 1 {
		t.Errorf("Xruns = %d, want 1", s.Xruns())
	}
	if f.recovered != 1 {
		t.Errorf("recovered = %d, want 1", f.recovered)
	}
}

func TestCloseUnblocksRead(t *testing.T) {
	parked := make(chan struct{})
	f := &fakePCM{block: make(chan struct{})}
	f.readFn = func() (int, error) {
		close(parked) // Read has entered ReadI and is about to park
		<-f.block     // park until Close unblocks us
		return 0, unix.EBADF
	}
	defer swapOpenPCM(f)()
	s, err := Open(Config{Device: hwAddrCard1, Rate: 48000, Channels: 1, Format: FormatS16LE})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	done := make(chan error, 1)
	go func() { _, e := s.Read(make([]byte, 96)); done <- e }()
	<-parked // Read is parked in ReadI, so the Close below races nothing
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case e := <-done:
		if !errors.Is(e, ErrClosed) {
			t.Fatalf("Read after Close = %v, want ErrClosed", e)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Read did not return after Close")
	}
}

// TestCheapChecksPrecedeResolution pins the ordering change in Open,
// SupportedRates and SupportedRatesVerified: cheap, device-independent inputs
// (rate/channels/format) must be validated before the device id is resolved, so
// an obviously invalid call never pays for a /proc + /sys enumeration. A STABLE
// id is used on purpose: with the roots pointing at nothing, reaching resolution
// would enumerate and fail with ErrDeviceGone, so getting a config/format error
// instead proves the cheap check ran first AND the enumeration was skipped. (A
// numeric id would short-circuit in parseNumericDeviceID without enumerating and
// so could not prove the skip.)
func TestCheapChecksPrecedeResolution(t *testing.T) {
	// setRoots mutates package vars, so no t.Parallel.
	tmp := t.TempDir()
	setRoots(t, filepath.Join(tmp, "no-proc"), filepath.Join(tmp, "no-sys"))

	const stableID = "usb:16d0:06f3:s=X:if=0,0" // well-formed; would enumerate on resolve

	wantConfigField := func(t *testing.T, err error, field string) {
		t.Helper()
		if errors.Is(err, ErrDeviceGone) {
			t.Fatalf("err = %v, want a config error before resolution; a resolution error means the enumeration was not skipped", err)
		}
		ce, ok := errors.AsType[*ConfigError](err)
		if !ok {
			t.Fatalf("err = %v, want *ConfigError", err)
		}
		if ce.Field != field {
			t.Errorf("ConfigError.Field = %q, want %q", ce.Field, field)
		}
	}

	t.Run("Open rejects rate before resolving", func(t *testing.T) {
		_, err := Open(Config{Device: stableID, Rate: 0, Channels: 1, Format: FormatS16LE})
		wantConfigField(t, err, "rate")
	})
	t.Run("Open rejects channels before resolving", func(t *testing.T) {
		_, err := Open(Config{Device: stableID, Rate: 48000, Channels: 0, Format: FormatS16LE})
		wantConfigField(t, err, "channels")
	})
	t.Run("Open rejects format before resolving", func(t *testing.T) {
		_, err := Open(Config{Device: stableID, Rate: 48000, Channels: 1, Format: Format(99)})
		if err == nil {
			t.Fatal("Open with an invalid format returned nil error")
		}
		if errors.Is(err, ErrDeviceGone) {
			t.Fatalf("Open err = %v, want a format error before resolution (enumeration not skipped)", err)
		}
		if _, ok := errors.AsType[*BadDeviceError](err); ok {
			t.Fatalf("Open err = %v, want a format error, not a device-id error (resolution should be skipped)", err)
		}
	})
	t.Run("SupportedRates rejects channels before resolving", func(t *testing.T) {
		_, err := SupportedRates(stableID, 0, FormatS16LE)
		wantConfigField(t, err, "channels")
	})
	t.Run("SupportedRatesVerified rejects channels before resolving", func(t *testing.T) {
		_, err := SupportedRatesVerified(stableID, 0, FormatS16LE)
		wantConfigField(t, err, "channels")
	})
}

func TestReadAfterCloseReturnsErrClosed(t *testing.T) {
	defer swapOpenPCM(&fakePCM{readFn: func() (int, error) { return 0, nil }})()
	s, err := Open(Config{Device: hwAddrCard1, Rate: 48000, Channels: 1, Format: FormatS16LE})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := s.Read(make([]byte, 96)); !errors.Is(err, ErrClosed) {
		t.Errorf("Read after Close = %v, want ErrClosed", err)
	}
}

// TestReadMapsRecoverEBADFToErrClosed covers the path where a concurrent Close
// makes Recover's own ioctls fail with EBADF: Read must report ErrClosed rather
// than leaking the raw driver error.
func TestReadMapsRecoverEBADFToErrClosed(t *testing.T) {
	fp := &fakePCM{
		readFn:    func() (int, error) { return 0, unix.ESTRPIPE }, // triggers Recover
		recoverFn: func(error) error { return &recoverError{unix.EBADF} },
	}
	defer swapOpenPCM(fp)()
	s, err := Open(Config{Device: hwAddrCard1, Rate: 48000, Channels: 1, Format: FormatS16LE})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	if _, err := s.Read(make([]byte, 96)); !errors.Is(err, ErrClosed) {
		t.Errorf("Read with Recover EBADF = %v, want ErrClosed", err)
	}
}

// recoverError wraps an errno the way alsa's ioctlError does, so errors.Is unwraps
// to the underlying errno.
type recoverError struct{ err error }

func (e *recoverError) Error() string { return "recover: " + e.err.Error() }
func (e *recoverError) Unwrap() error { return e.err }

// TestReadMapsDeviceGoneToErrDeviceGone covers a surprise disconnect mid-stream:
// an unrecoverable read errno signalling the device disappeared must surface as
// ErrDeviceGone (not a raw driver errno), so a caller can retire the device with
// errors.Is(err, ErrDeviceGone). Each errno is wrapped like alsa's ioctlError to
// prove translation unwraps through the driver error, not just a bare errno.
func TestReadMapsDeviceGoneToErrDeviceGone(t *testing.T) {
	for _, errno := range []unix.Errno{unix.ENODEV, unix.ENXIO, unix.ENOENT} {
		t.Run(errno.Error(), func(t *testing.T) {
			fp := &fakePCM{readFn: func() (int, error) { return 0, &recoverError{errno} }}
			defer swapOpenPCM(fp)()
			s, err := Open(Config{Device: hwAddrCard1, Rate: 48000, Channels: 1, Format: FormatS16LE})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer func() {
				if err := s.Close(); err != nil {
					t.Errorf("Close: %v", err)
				}
			}()
			if _, err := s.Read(make([]byte, 96)); !errors.Is(err, ErrDeviceGone) {
				t.Errorf("Read with %v = %v, want ErrDeviceGone", errno, err)
			}
		})
	}
}

// TestReadPassesThroughNonDeviceGoneError guards the other half of
// terminalError's contract: an unrecoverable errno that is NOT a
// device-gone code (EIO is a genuine read fault on a device still present) must
// surface unchanged, never relabelled ErrDeviceGone. Without this, widening the
// mapping (a stray default: return ErrDeviceGone) would slip through green. Here
// EIO is a failed recovery (the fake Recover returns it unchanged), not a first
// stall, which Recover would restart.
func TestReadPassesThroughNonDeviceGoneError(t *testing.T) {
	stubSettleSleep(t, nil)
	fp := &fakePCM{readFn: func() (int, error) { return 0, &recoverError{unix.EIO} }}
	defer swapOpenPCM(fp)()
	s, err := Open(Config{Device: hwAddrCard1, Rate: 48000, Channels: 1, Format: FormatS16LE})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	_, err = s.Read(make([]byte, 96))
	if errors.Is(err, ErrDeviceGone) {
		t.Errorf("Read with EIO = %v, want it passed through, not ErrDeviceGone", err)
	}
	if !errors.Is(err, unix.EIO) {
		t.Errorf("Read with EIO = %v, want it to unwrap to EIO", err)
	}
}

// TestOpenMapsUnsupportedFormat covers the ZOOM AMS-24 symptom from issue #9:
// when Negotiate rejects the channel/format combination (its initial HW_REFINE
// EINVALs), Open must return a typed *BadFormatError carrying the requested
// channels and format, not leak the raw "alsa: HW_REFINE: invalid argument".
func TestOpenMapsUnsupportedFormat(t *testing.T) {
	fp := &fakePCM{negErr: &alsa.BadFormatError{Channels: 1, Format: alsa.FormatS16LE}}
	defer swapOpenPCM(fp)()
	_, err := Open(Config{Device: hwAddrCard1, Rate: 48000, Channels: 1, Format: FormatS16LE})
	bfe, ok := errors.AsType[*BadFormatError](err)
	if !ok {
		t.Fatalf("Open with unsupported format = %v, want *BadFormatError", err)
	}
	if bfe.Channels != 1 || bfe.Format != FormatS16LE || bfe.Rate != 0 {
		t.Errorf("BadFormatError = %+v, want {Rate:0, Channels:1, Format:s16}", bfe)
	}
	if bfe.MinChannels != 0 || bfe.MaxChannels != 0 {
		t.Errorf("channel range = %d..%d, want 0..0 when the backend reports none", bfe.MinChannels, bfe.MaxChannels)
	}
}

// TestOpenMapsUnsupportedFormatWithRange checks the channel range the device
// accepts reaches the public error.
func TestOpenMapsUnsupportedFormatWithRange(t *testing.T) {
	fp := &fakePCM{negErr: &alsa.BadFormatError{Channels: 1, Format: alsa.FormatS32LE, MinChannels: 4, MaxChannels: 4}}
	defer swapOpenPCM(fp)()
	_, err := Open(Config{Device: hwAddrCard1, Rate: 48000, Channels: 1, Format: FormatS32LE})
	bfe, ok := errors.AsType[*BadFormatError](err)
	if !ok {
		t.Fatalf("Open with unsupported format = %v, want *BadFormatError", err)
	}
	if bfe.MinChannels != 4 || bfe.MaxChannels != 4 {
		t.Errorf("channel range = %d..%d, want 4..4", bfe.MinChannels, bfe.MaxChannels)
	}
}

// TestOpenMapsGeometryError checks a refused period geometry surfaces as the
// public *GeometryError, not as a bad rate or a config error.
func TestOpenMapsGeometryError(t *testing.T) {
	fp := &fakePCM{negErr: &alsa.GeometryError{Rate: 44100, PeriodFrames: 896, Periods: 4, Err: unix.EINVAL}}
	defer swapOpenPCM(fp)()
	_, err := Open(Config{Device: hwAddrCard1, Rate: 44100, Channels: 2, Format: FormatS16LE})
	ge, ok := errors.AsType[*GeometryError](err)
	if !ok {
		t.Fatalf("Open = %v, want *GeometryError", err)
	}
	if ge.Rate != 44100 || ge.PeriodFrames != 896 || ge.Periods != 4 {
		t.Errorf("GeometryError = %+v, want 44100 Hz, 896 x 4", ge)
	}
	if !errors.Is(err, unix.EINVAL) {
		t.Errorf("GeometryError does not unwrap to EINVAL: %v", err)
	}
	_, isRate := errors.AsType[*BadRateError](err)
	_, isConfig := errors.AsType[*ConfigError](err)
	if isRate || isConfig {
		t.Errorf("geometry refusal reported as %T", err)
	}
}

// TestOpenMapsBadRate confirms the existing rate path still yields a public
// *BadRateError after the translate function was broadened.
func TestOpenMapsBadRate(t *testing.T) {
	fp := &fakePCM{negErr: &alsa.BadRateError{Requested: 256000, Min: 44100, Max: 96000}}
	defer swapOpenPCM(fp)()
	_, err := Open(Config{Device: hwAddrCard1, Rate: 256000, Channels: 2, Format: FormatS32LE})
	bre, ok := errors.AsType[*BadRateError](err)
	if !ok {
		t.Fatalf("Open with bad rate = %v, want *BadRateError", err)
	}
	if bre.Requested != 256000 || bre.Min != 44100 || bre.Max != 96000 {
		t.Errorf("BadRateError = %+v, want {256000, 44100, 96000}", bre)
	}
}

// TestOpenMapsDeviceGone covers a device removed between enumeration and Open:
// a device-gone errno from Negotiate must surface as ErrDeviceGone (issue #10),
// matching what Read and SupportedRates already do. Each errno is wrapped like
// alsa's ioctlError to prove translation unwraps through the driver error.
func TestOpenMapsDeviceGone(t *testing.T) {
	for _, errno := range []unix.Errno{unix.ENODEV, unix.ENXIO, unix.ENOENT} {
		t.Run(errno.Error(), func(t *testing.T) {
			fp := &fakePCM{negErr: &recoverError{errno}}
			defer swapOpenPCM(fp)()
			_, err := Open(Config{Device: hwAddrCard1, Rate: 48000, Channels: 2, Format: FormatS32LE})
			if !errors.Is(err, ErrDeviceGone) {
				t.Errorf("Open with %v = %v, want ErrDeviceGone", errno, err)
			}
		})
	}
}

// TestOpenPassesThroughOtherError guards the other half of translateOpenError:
// an error that is neither a bad rate, nor a bad format, nor device-gone (EIO is
// a genuine fault on a present device) must surface unchanged, never relabelled.
func TestOpenPassesThroughOtherError(t *testing.T) {
	stubSettleSleep(t, nil)
	fp := &fakePCM{negErr: &recoverError{unix.EIO}}
	defer swapOpenPCM(fp)()
	_, err := Open(Config{Device: hwAddrCard1, Rate: 48000, Channels: 2, Format: FormatS32LE})
	if errors.Is(err, ErrDeviceGone) {
		t.Errorf("Open with EIO = %v, want it passed through, not ErrDeviceGone", err)
	}
	if !errors.Is(err, unix.EIO) {
		t.Errorf("Open with EIO = %v, want it to unwrap to EIO", err)
	}
}

// TestOpenMapsOpenTimeDeviceGone covers a device that is absent or removed at
// OPEN time (the PCM node is missing or the driver reports the card gone): the
// failure comes from openPCM, not Negotiate, and must still surface as
// ErrDeviceGone so a caller can classify it the same way as a mid-stream loss.
// This is the open-failure path that the Negotiate-injected tests cannot reach.
func TestOpenMapsOpenTimeDeviceGone(t *testing.T) {
	for _, errno := range []unix.Errno{unix.ENODEV, unix.ENXIO, unix.ENOENT} {
		t.Run(errno.Error(), func(t *testing.T) {
			defer swapOpenPCMError(&recoverError{errno})()
			_, err := Open(Config{Device: hwAddrCard1, Rate: 48000, Channels: 2, Format: FormatS32LE})
			if !errors.Is(err, ErrDeviceGone) {
				t.Errorf("Open with openPCM %v = %v, want ErrDeviceGone", errno, err)
			}
		})
	}
}

// TestOpenMapsOpenTimeBusy covers a device held exclusively by another
// application at open time: openPCM fails with EBUSY, which Open must classify
// as ErrDeviceInUse, matching what SupportedRates already returns for the same
// condition.
func TestOpenMapsOpenTimeBusy(t *testing.T) {
	defer swapOpenPCMError(&recoverError{unix.EBUSY})()
	_, err := Open(Config{Device: hwAddrCard1, Rate: 48000, Channels: 2, Format: FormatS32LE})
	if !errors.Is(err, ErrDeviceInUse) {
		t.Errorf("Open with openPCM EBUSY = %v, want ErrDeviceInUse", err)
	}
}

// TestOpenPassesThroughOpenTimeOtherError guards the open-failure arm's default:
// a non-classifiable open error (EACCES after both O_RDWR and O_RDONLY fail) must
// surface unchanged, not be relabelled device-gone or device-in-use.
func TestOpenPassesThroughOpenTimeOtherError(t *testing.T) {
	defer swapOpenPCMError(&recoverError{unix.EACCES})()
	_, err := Open(Config{Device: hwAddrCard1, Rate: 48000, Channels: 2, Format: FormatS32LE})
	if errors.Is(err, ErrDeviceGone) || errors.Is(err, ErrDeviceInUse) {
		t.Errorf("Open with openPCM EACCES = %v, want it passed through", err)
	}
	if !errors.Is(err, unix.EACCES) {
		t.Errorf("Open with openPCM EACCES = %v, want it to unwrap to EACCES", err)
	}
}

// TestOpenOpenTimeEIOIsReturnedAtOnce pins the open-time arm of a removal still
// in progress: snd-usb-audio fails the open of the PCM node with EIO while its
// chip shuts down, there is no fd to probe, so Open returns the EIO unchanged
// and without waiting, not ErrDeviceGone.
func TestOpenOpenTimeEIOIsReturnedAtOnce(t *testing.T) {
	waits := stubSettleSleep(t, nil)
	defer swapOpenPCMError(&recoverError{unix.EIO})()
	_, err := Open(Config{Device: hwAddrCard1, Rate: 48000, Channels: 2, Format: FormatS32LE})
	if !errors.Is(err, unix.EIO) || errors.Is(err, ErrDeviceGone) {
		t.Errorf("Open with openPCM EIO = %v, want the EIO unchanged, not ErrDeviceGone", err)
	}
	if *waits != 0 {
		t.Errorf("waits = %d, want 0", *waits)
	}
}

// TestStartSucceeds covers Start's success path (no injected error): it must
// return nil and not be tripped by the error-classification arms.
func TestStartSucceeds(t *testing.T) {
	defer swapOpenPCM(&fakePCM{})()
	s, err := Open(Config{Device: hwAddrCard1, Rate: 48000, Channels: 2, Format: FormatS32LE})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	if err := s.Start(); err != nil {
		t.Errorf("Start = %v, want nil", err)
	}
}

// TestStartAfterCloseReturnsErrClosed covers Start's top closed-guard: starting a
// closed stream returns ErrClosed without touching the device.
func TestStartAfterCloseReturnsErrClosed(t *testing.T) {
	defer swapOpenPCM(&fakePCM{startErr: &recoverError{unix.ENODEV}})()
	s, err := Open(Config{Device: hwAddrCard1, Rate: 48000, Channels: 2, Format: FormatS32LE})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := s.Start(); !errors.Is(err, ErrClosed) {
		t.Errorf("Start after Close = %v, want ErrClosed (even with a device-gone startErr)", err)
	}
}

// TestStartMapsDeviceGone covers a device unplugged between Open and Start: the
// device-gone errno from the START ioctl must surface as ErrDeviceGone (issue
// #10) so the whole lifecycle classifies a lost device the same way.
func TestStartMapsDeviceGone(t *testing.T) {
	for _, errno := range []unix.Errno{unix.ENODEV, unix.ENXIO, unix.ENOENT} {
		t.Run(errno.Error(), func(t *testing.T) {
			fp := &fakePCM{startErr: &recoverError{errno}}
			defer swapOpenPCM(fp)()
			s, err := Open(Config{Device: hwAddrCard1, Rate: 48000, Channels: 2, Format: FormatS32LE})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer func() {
				if err := s.Close(); err != nil {
					t.Errorf("Close: %v", err)
				}
			}()
			if err := s.Start(); !errors.Is(err, ErrDeviceGone) {
				t.Errorf("Start with %v = %v, want ErrDeviceGone", errno, err)
			}
		})
	}
}

// TestStartMapsEBADFToErrClosed keeps the concurrent-Close race: an EBADF from
// START (Close won the fd) is reported as ErrClosed, not a raw errno.
func TestStartMapsEBADFToErrClosed(t *testing.T) {
	fp := &fakePCM{startErr: &recoverError{unix.EBADF}}
	defer swapOpenPCM(fp)()
	s, err := Open(Config{Device: hwAddrCard1, Rate: 48000, Channels: 2, Format: FormatS32LE})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	if err := s.Start(); !errors.Is(err, ErrClosed) {
		t.Errorf("Start with EBADF = %v, want ErrClosed", err)
	}
}

// TestStartPassesThroughOtherError guards Start's default arm: a non-device-gone,
// non-EBADF error (EIO on a present device) must surface unchanged.
func TestStartPassesThroughOtherError(t *testing.T) {
	stubSettleSleep(t, nil)
	fp := &fakePCM{startErr: &recoverError{unix.EIO}}
	defer swapOpenPCM(fp)()
	s, err := Open(Config{Device: hwAddrCard1, Rate: 48000, Channels: 2, Format: FormatS32LE})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	err = s.Start()
	if errors.Is(err, ErrDeviceGone) || errors.Is(err, ErrClosed) {
		t.Errorf("Start with EIO = %v, want it passed through", err)
	}
	if !errors.Is(err, unix.EIO) {
		t.Errorf("Start with EIO = %v, want it to unwrap to EIO", err)
	}
}

func TestOpenRejectsBadConfig(t *testing.T) {
	defer swapOpenPCM(&fakePCM{readFn: func() (int, error) { return 0, nil }})()
	tests := []Config{
		{Device: "nonsense", Rate: 48000, Channels: 1, Format: FormatS16LE},
		{Device: hwAddrCard1, Rate: 0, Channels: 1, Format: FormatS16LE},
		{Device: hwAddrCard1, Rate: 48000, Channels: 0, Format: FormatS16LE},
		{Device: hwAddrCard1, Rate: 48000, Channels: 1, Format: Format(99)},
	}
	for _, cfg := range tests {
		if _, err := Open(cfg); err == nil {
			t.Errorf("Open(%+v) = nil error, want failure", cfg)
		}
	}
}
