//go:build linux

package alsa

const (
	swProtoTstampType = 2<<16 | 0<<8 | 12 // SNDRV_PROTOCOL_VERSION(2, 0, 12)
	tstampMonotonic   = 1                 // SNDRV_PCM_TSTAMP_TYPE_MONOTONIC
)

// SwParams mirrors struct snd_pcm_sw_params. This backend configures AvailMin
// (wakeup threshold), StartThreshold (above the buffer size, so capture starts on
// an explicit START or on a read of more than the buffer), StopThreshold (the
// buffer size, so an overrun stops the stream and is reported), Boundary (the
// pointer-wrap boundary), and Proto and TstampType (together the clock of
// trigger_tstamp in STATUS); the rest are carried so the struct matches the
// kernel ABI. Boundary and the threshold fields are snd_pcm_uframes_t (see
// uframes: 8-byte unsigned long on LP64, 4-byte on ILP32), which changes the
// field offsets and the struct size between word sizes. Offsets are asserted per
// word size in layout_{lp64,ilp32}_test.go.
type SwParams struct {
	TstampMode       int32
	PeriodStep       uint32
	SleepMin         uint32
	AvailMin         uframes
	XferAlign        uframes
	StartThreshold   uframes
	StopThreshold    uframes
	SilenceThreshold uframes
	SilenceSize      uframes
	Boundary         uframes
	Proto            uint32
	TstampType       uint32
	Reserved         [56]uint8
}
