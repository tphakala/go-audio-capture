//go:build linux

package capture

import (
	"errors"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/tphakala/go-audio-capture/internal/alsa"
)

// openGeometry opens cfg on hwAddrCard1 through the fake PCM and returns the fake,
// which holds the geometry Negotiate was asked for, and the config Negotiated
// reports.
func openGeometry(t *testing.T, cfg Config) (*fakePCM, Config) {
	t.Helper()
	f := &fakePCM{}
	defer swapOpenPCM(f)()
	cfg.Device = hwAddrCard1
	s, err := Open(cfg)
	if err != nil {
		t.Fatalf("Open(%+v): %v", cfg, err)
	}
	defer func() { _ = s.Close() }()
	return f, s.Negotiated().Config
}

// geometryConfig is odCfg at rate with a requested period size and count.
func geometryConfig(rate, periodFrames, periods int) Config {
	cfg := odCfg
	cfg.Rate, cfg.PeriodFrames, cfg.Periods = rate, periodFrames, periods
	return cfg
}

func TestOpenRaisesGeometryBelowFloor(t *testing.T) {
	tests := []struct {
		name                  string
		rate, frames, periods int
		wantFrames, wantN     int
	}{
		{"issue repro 8x4", 48000, 8, 4, 48, 20},
		{"period raised then periods", 48000, 16, 16, 48, 20},
		{"default periods then buffer floor", 48000, 24, 0, 48, 20},
		{"aloop silent-loss geometry", 48000, 48, 2, 48, 20},
		{"period fine, buffer raised", 48000, 480, 1, 480, 2},
		{"one period", 48000, 960, 1, 960, 2},
		{"44.1 kHz rounds up", 44100, 30, 4, 45, 20},
		{"384 kHz", 384000, 100, 4, 384, 20},
		{"8 kHz", 8000, 4, 2, 8, 20},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, neg := openGeometry(t, geometryConfig(tt.rate, tt.frames, tt.periods))
			gf, gn := f.gotPeriodFrames, f.gotPeriods
			if gf != tt.wantFrames || gn != tt.wantN {
				t.Errorf("Negotiate got %d x %d, want %d x %d", gf, gn, tt.wantFrames, tt.wantN)
			}
			if neg.PeriodFrames != tt.wantFrames || neg.Periods != tt.wantN {
				t.Errorf("Negotiated %d x %d, want %d x %d", neg.PeriodFrames, neg.Periods, tt.wantFrames, tt.wantN)
			}
		})
	}
}

func TestOpenRejectsNegativeGeometry(t *testing.T) {
	tests := []struct {
		name      string
		cfg       Config
		wantField string
	}{
		{"negative period", Config{PeriodFrames: -1}, "periodFrames"},
		{"negative periods", Config{Periods: -1}, "periods"},
		{"negative buffer", Config{BufferFrames: -1}, "bufferFrames"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withOpenPCM(t, func(_, _ int) (pcm, error) {
				t.Fatal("openPCM called for an invalid config")
				return nil, errors.New("unexpected openPCM")
			})
			cfg := tt.cfg
			cfg.Device, cfg.Rate, cfg.Channels, cfg.Format = hwAddrCard1, 48000, 1, FormatS16LE
			_, err := Open(cfg)
			ce, ok := errors.AsType[*ConfigError](err)
			if !ok || ce.Field != tt.wantField {
				t.Fatalf("Open err = %v, want *ConfigError field %q", err, tt.wantField)
			}
			_, err = OpenDevice(DeviceInfo{ID: hwAddrCard1, Card: 1, Device: 0}, cfg)
			if ce, ok := errors.AsType[*ConfigError](err); !ok || ce.Field != tt.wantField {
				t.Fatalf("OpenDevice err = %v, want *ConfigError field %q", err, tt.wantField)
			}
		})
	}
}

func TestOpenDefaultGeometryUnchangedByFloor(t *testing.T) {
	for _, rate := range []int{1, 49, 99, 100, 8000, 22050, 44100, 48000, 96000, 192000, 384000, 768000} {
		f, _ := openGeometry(t, geometryConfig(rate, 0, 0))
		gf, gn := f.gotPeriodFrames, f.gotPeriods
		if wf := alsa.DefaultPeriodFrames(rate); gf != wf || gn != alsa.DefaultPeriods {
			t.Errorf("rate %d: Negotiate got %d x %d, want default %d x %d", rate, gf, gn, wf, alsa.DefaultPeriods)
		}
	}
}

func TestOpenGeometryAtOrAboveFloorUnchanged(t *testing.T) {
	for _, g := range [][2]int{{48, 20}, {96, 10}, {960, 2}, {4096, 8}} {
		f, neg := openGeometry(t, geometryConfig(48000, g[0], g[1]))
		gf, gn := f.gotPeriodFrames, f.gotPeriods
		if gf != g[0] || gn != g[1] || neg.PeriodFrames != g[0] || neg.Periods != g[1] {
			t.Errorf("48000 %d x %d: Negotiate %d x %d, Negotiated %d x %d, want unchanged", g[0], g[1], gf, gn, neg.PeriodFrames, neg.Periods)
		}
	}
}

func ceilDiv(a, b uint64) uint64 { return (a + b - 1) / b }

func TestGeometryFloorProperties(t *testing.T) {
	check := func(rate, pf, np int) {
		t.Helper()
		gf, gn := applyGeometryFloor(rate, pf, np)
		if gf < pf || gn < np {
			t.Fatalf("(%d,%d,%d) lowered to %d x %d", rate, pf, np, gf, gn)
		}
		if uint64(gf) < ceilDiv(uint64(rate), 1000) {
			t.Fatalf("(%d,%d,%d): period %d below 1 ms", rate, pf, np, gf)
		}
		if gn < 2 {
			t.Fatalf("(%d,%d,%d): %d x %d has fewer than 2 periods", rate, pf, np, gf, gn)
		}
		if uint64(gn) < ceilDiv(ceilDiv(uint64(rate), 50), uint64(gf)) {
			t.Fatalf("(%d,%d,%d): %d x %d below 20 ms buffer", rate, pf, np, gf, gn)
		}
		if f2, n2 := applyGeometryFloor(rate, gf, gn); f2 != gf || n2 != gn {
			t.Fatalf("(%d,%d,%d): not idempotent, %d x %d -> %d x %d", rate, pf, np, gf, gn, f2, n2)
		}
		meets := uint64(pf) >= ceilDiv(uint64(rate), 1000) && np >= 2 && uint64(np) >= ceilDiv(ceilDiv(uint64(rate), 50), uint64(pf))
		if meets && (gf != pf || gn != np) {
			t.Fatalf("(%d,%d,%d) already meets the floor but became %d x %d", rate, pf, np, gf, gn)
		}
	}
	r := rand.New(rand.NewPCG(1, 2))
	for range 20000 {
		pf := 1 + r.IntN(5000)
		np := 1 + r.IntN(64)
		switch r.IntN(4) {
		case 0:
			pf = 1 + r.IntN(math.MaxInt)
		case 1:
			np = 1 + r.IntN(math.MaxInt)
		}
		check(1+r.IntN(1_000_000), pf, np)
	}
	check(math.MaxInt32, math.MaxInt, 1)
	check(math.MaxInt32, 1, 1)
	check(1, 1, 1)
}

func TestOpenDeviceAppliesGeometryFloor(t *testing.T) {
	useFixture(t, hostLayout())
	d := mustResolve(t, wantSerialID)
	f := &fakePCM{}
	defer swapOpenPCM(f)()
	cfg := odCfg
	cfg.PeriodFrames, cfg.Periods = 8, 4
	s, err := OpenDevice(d, cfg)
	if err != nil {
		t.Fatalf("OpenDevice: %v", err)
	}
	defer func() { _ = s.Close() }()
	wantF, wantN := applyGeometryFloor(cfg.Rate, 8, 4)
	if wantF == 8 || f.gotPeriodFrames != wantF || f.gotPeriods != wantN {
		t.Errorf("Negotiate got %d x %d, want raised %d x %d", f.gotPeriodFrames, f.gotPeriods, wantF, wantN)
	}
}

func TestReopenWithNegotiatedKeepsGeometry(t *testing.T) {
	f1, neg := openGeometry(t, geometryConfig(48000, 8, 4))
	f2, _ := openGeometry(t, neg)
	if f2.gotPeriodFrames != f1.gotPeriodFrames || f2.gotPeriods != f1.gotPeriods {
		t.Errorf("reopen Negotiate got %d x %d, first open got %d x %d", f2.gotPeriodFrames, f2.gotPeriods, f1.gotPeriodFrames, f1.gotPeriods)
	}
	if neg.BufferFrames != 960 || f2.gotMinBuffer != 960 {
		t.Errorf("Negotiated buffer = %d, reopen asked for a minimum of %d, want 960 both", neg.BufferFrames, f2.gotMinBuffer)
	}
	if f2.gotPeriodFrames != 48 || f2.gotPeriods != 20 {
		t.Errorf("reopen Negotiate got %d x %d, want 48 x 20", f2.gotPeriodFrames, f2.gotPeriods)
	}
}

func TestOpenMinBufferRequest(t *testing.T) {
	// The default is a time, whatever the period is. The 20 ms floor reaches Negotiate
	// as part of the minimum buffer, so it holds on the period size the driver grants.
	for _, tt := range []struct{ rate, period, periods, buffer, want int }{
		{48000, 0, 0, 0, 96000},
		{48000, 2880, 0, 0, 96000},
		{math.MaxInt32, 0, 0, 0, math.MaxInt32 - 1}, // twice the rate does not fit an int32
		{48000, 0, 3, 0, 0},
		{48000, 0, 0, 1, 960},
		{44100, 0, 3, 1, 882},
		{48000, 0, 0, math.MaxInt32, math.MaxInt32},
	} {
		cfg := geometryConfig(tt.rate, tt.period, tt.periods)
		cfg.BufferFrames = tt.buffer
		f, _ := openGeometry(t, cfg)
		if f.gotMinBuffer != tt.want {
			t.Errorf("%+v: Negotiate got minimum %d", tt, f.gotMinBuffer)
		}
	}
}

func TestOpenShortensARefusedDefaultBuffer(t *testing.T) {
	type ask struct{ period, periods, minBuffer int }
	refuse := func(most int) func(ask) error {
		return func(a ask) error {
			if n := max(a.periods, (a.minBuffer+a.period-1)/a.period); n > most {
				return &alsa.GeometryError{Rate: 48000, PeriodFrames: a.period, Periods: n, Err: unix.ENOMEM}
			}
			return nil
		}
	}
	gone := func(ask) error { return unix.ENODEV }
	for _, tt := range []struct {
		name    string
		cfg     Config
		answer  func(ask) error
		asks    []ask
		wantErr error
	}{
		{"half a second fits", Config{}, refuse(25), []ask{{960, 4, 96000}, {960, 50, 0}, {960, 25, 0}}, nil},
		{"only 20 ms x 4 fits", Config{}, refuse(4), []ask{{960, 4, 96000}, {960, 50, 0}, {960, 25, 0}, {960, 12, 0}, {960, 6, 0}, {960, 4, 0}}, nil},
		{"nothing fits", Config{PeriodFrames: 24000}, refuse(1), []ask{{24000, 4, 96000}, {24000, 4, 0}}, unix.ENOMEM},
		{"own buffer", Config{BufferFrames: 96000}, refuse(25), []ask{{960, 4, 96000}}, unix.ENOMEM},
		{"own period count", Config{Periods: 100}, refuse(25), []ask{{960, 100, 0}}, unix.ENOMEM},
		{"device gone", Config{}, gone, []ask{{960, 4, 96000}}, ErrDeviceGone},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakePCM{}
			var asks []ask
			f.negFn = func() error {
				a := ask{f.gotPeriodFrames, f.gotPeriods, f.gotMinBuffer}
				asks = append(asks, a)
				return tt.answer(a)
			}
			defer swapOpenPCM(f)()
			cfg := tt.cfg
			cfg.Device, cfg.Rate, cfg.Channels, cfg.Format = hwAddrCard1, 48000, 1, FormatS16LE
			s, err := Open(cfg)
			if err == nil {
				defer func() { _ = s.Close() }()
			}
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("Open err = %v, want %v", err, tt.wantErr)
			}
			if _, geometry := errors.AsType[*GeometryError](err); geometry != errors.Is(tt.wantErr, unix.ENOMEM) {
				t.Errorf("Open err = %v, want a *GeometryError only for a refused geometry", err)
			}
			if !slices.Equal(asks, tt.asks) {
				t.Errorf("Negotiate got %v, want %v", asks, tt.asks)
			}
		})
	}
}

func TestRejectsValuesPastInt32(t *testing.T) {
	if strconv.IntSize == 32 {
		t.Skip("an int cannot exceed the limit on this build")
	}
	// Each value past 2^32 wraps to a valid one when narrowed to 32 bits, which is
	// how 2^32+48000 opened at 48 kHz. The addition is done in int64 so the file
	// compiles on 32-bit builds.
	wrap := func(v int64) int { return int(1<<32 + v) }
	withOpenPCM(t, func(_, _ int) (pcm, error) {
		t.Error("openPCM called for an invalid config")
		return nil, errShouldNotOpen
	})
	wantField := func(field string, err error) {
		t.Helper()
		if ce, ok := errors.AsType[*ConfigError](err); !ok || ce.Field != field {
			t.Errorf("err = %v, want *ConfigError for %s", err, field)
		}
	}
	openWith := func(set func(c *Config)) error {
		cfg := odCfg
		cfg.Device = hwAddrCard1
		set(&cfg)
		_, err := Open(cfg)
		return err
	}
	wantField("rate", openWith(func(c *Config) { c.Rate = wrap(48000) }))
	wantField("channels", openWith(func(c *Config) { c.Channels = wrap(1) }))
	wantField("periodFrames", openWith(func(c *Config) { c.PeriodFrames = wrap(480) }))
	wantField("periods", openWith(func(c *Config) { c.Periods = wrap(4) }))
	wantField("bufferFrames", openWith(func(c *Config) { c.BufferFrames = wrap(3840) }))
	// 2^31, the first value above the limit, fits the kernel's unsigned fields.
	wantField("bufferFrames", openWith(func(c *Config) { c.BufferFrames = wrap(-1 << 31) }))
	_, err := SupportedRates(hwAddrCard1, wrap(1), FormatS16LE)
	wantField("channels", err)
}
