//go:build linux

package alsa

import "unsafe"

// pcmStateRunning is SNDRV_PCM_STATE_RUNNING.
const pcmStateRunning = 3

// timespec mirrors the kernel's struct timespec: two longs. On ILP32 that is the
// time32 form, which every kernel accepts for the STATUS ioctl number built from
// it; its 32-bit seconds hold a CLOCK_MONOTONIC stamp (time since boot).
type timespec struct {
	Sec  clong
	Nsec clong
}

// pcmStatus mirrors struct snd_pcm_status. Only TriggerTstamp and Avail are read.
type pcmStatus struct {
	State               int32
	TriggerTstamp       timespec // last START, stop, suspend or resume
	Tstamp              timespec
	ApplPtr             uframes
	HwPtr               uframes
	Delay               sframes
	Avail               uframes // captured and not yet read
	AvailMax            uframes
	Overrange           uframes
	SuspendedState      int32
	AudioTstampData     uint32
	AudioTstamp         timespec
	DriverTstamp        timespec
	AudioTstampAccuracy uint32
	Reserved            [52 - 2*unsafe.Sizeof(timespec{})]uint8
}

// Status is the part of SNDRV_PCM_IOCTL_STATUS the loss estimate needs.
type Status struct {
	Running bool  // false once an overrun or a suspend stopped the stream
	Avail   int64 // frames captured and not yet read
	Trigger int64 // CLOCK_MONOTONIC ns of the last start, stop, suspend or resume
}

// Status reads the stream's pointers and its last trigger time.
func (p *PCM) Status() (Status, error) {
	var st pcmStatus
	if err := p.guardedIoctl(iocStatus, unsafe.Pointer(&st)); err != nil {
		return Status{}, &ioctlError{Op: "STATUS", Err: err}
	}
	return Status{
		Running: st.State == pcmStateRunning,
		Avail:   int64(st.Avail),
		Trigger: int64(st.TriggerTstamp.Sec)*1e9 + int64(st.TriggerTstamp.Nsec),
	}, nil
}
