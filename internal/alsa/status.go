//go:build linux

package alsa

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	pcmStateRunning   = 3 // SNDRV_PCM_STATE_RUNNING
	pcmStateSuspended = 7 // SNDRV_PCM_STATE_SUSPENDED
)

// pcmStatus mirrors struct snd_pcm_status. Only State, SuspendedState,
// TriggerTstamp and Avail are read. On ILP32 unix.Timespec is the time32 form,
// which every kernel accepts for the STATUS ioctl number built from it; its
// 32-bit seconds hold a CLOCK_MONOTONIC stamp (time since boot).
type pcmStatus struct {
	State               int32
	TriggerTstamp       unix.Timespec // last START, stop, suspend or resume
	Tstamp              unix.Timespec
	ApplPtr             uframes
	HwPtr               uframes
	Delay               sframes
	Avail               uframes // captured and not yet read
	AvailMax            uframes
	Overrange           uframes
	SuspendedState      int32
	AudioTstampData     uint32
	AudioTstamp         unix.Timespec
	DriverTstamp        unix.Timespec
	AudioTstampAccuracy uint32
	Reserved            [52 - 2*unsafe.Sizeof(unix.Timespec{})]uint8
}

// Status is the part of SNDRV_PCM_IOCTL_STATUS the loss estimate needs.
type Status struct {
	Running bool  // false once an overrun or a suspend stopped the stream
	Avail   int64 // frames captured and not yet read
	Trigger int64 // CLOCK_MONOTONIC ns of the last start, stop, suspend or resume; 0 when a suspend overwrote the stop
}

// Status reads the stream's pointers and its last trigger time. Like ReadI it is for the
// one goroutine that reads, because it reuses a struct, which the kernel fills completely.
func (p *PCM) Status() (Status, error) {
	st := &p.status
	if err := p.guardedIoctl(iocStatus, unsafe.Pointer(st)); err != nil {
		return Status{}, &ioctlError{Op: "STATUS", Err: err}
	}
	out := Status{
		Running: st.State == pcmStateRunning,
		Avail:   int64(st.Avail),
		Trigger: st.TriggerTstamp.Nano(),
	}
	if st.State == pcmStateSuspended && st.SuspendedState != pcmStateRunning {
		// A suspend also stamps a stream that an overrun had already stopped
		// (snd_pcm_post_suspend), while the pointers stay frozen at the overrun.
		out.Trigger = 0
	}
	return out, nil
}
