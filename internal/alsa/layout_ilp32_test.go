//go:build linux && (386 || arm)

package alsa

// ILP32 (386, arm) kernel ABI, verified 2026-09-03 by compiling the same
// offsetof/sizeof probe against /usr/include/sound/asound.h with `gcc -m32`
// (sizeof(long)=4, sizeof(void*)=4). The PCM structures have no 8-byte-aligned
// field, so the maximum alignment is 4 and their layout is identical across every
// little-endian ILP32 ABI: the i386 probe is a valid oracle for arm there (ARM's
// 8-byte alignment of long long/double never comes into play). The control
// interface is the exception: snd_ctl_elem_value holds a long long, so its layout
// differs between 386 (layout_386_test.go) and arm (layout_arm_test.go), and only
// the structures and numbers below the "Control interface" comment are shared.
// A 32-bit process reaches
// these same numbers on a 64-bit kernel through the compat_ioctl path
// (snd_pcm_ioctl_compat), so the GOARCH=386-on-x86_64 test run exercises the real
// kernel ABI, not an emulation of it.
//
//	HWPARAMS_SIZE=604 SWPARAMS_SIZE=104 XFERI_SIZE=12
//	hw: masks@4 mres@100 intervals@260 ires@404 rmask@512 fifo@536 sync@540 reserved@556
//	sw: avail_min@12 start_threshold@20 boundary@36 proto@40 reserved@48
//	PVERSION=0x80044100 HW_REFINE=0xc25c4110 HW_PARAMS=0xc25c4111 SW_PARAMS=0xc0684113
//	PREPARE=0x4140 START=0x4142 DROP=0x4143 RESUME=0x4147 READI=0x800c4151
const (
	// Mask ([8]uint32) and Interval (three uint32) are all-uint32, so these sizes
	// are the same on every arch; they are pinned here per file to keep each table
	// a complete probe snapshot.
	wantMaskSize     = 32
	wantIntervalSize = 12

	wantHwParamsSize = 604
	wantHwMasks      = 4
	wantHwMres       = 100
	wantHwIntervals  = 260
	wantHwIres       = 404
	wantHwRmask      = 512
	wantHwFifoSize   = 536
	wantHwSync       = 540
	wantHwReserved   = 556

	wantSwParamsSize     = 104
	wantSwAvailMin       = 12
	wantSwStartThreshold = 20
	wantSwBoundary       = 36
	wantSwProto          = 40
	wantSwReserved       = 48

	wantStatusSize        = 108
	wantStatusTrigger     = 4
	wantStatusApplPtr     = 20
	wantStatusAvail       = 32
	wantStatusSuspended   = 44
	wantStatusAudioTstamp = 52
	wantStatusReserved    = 72

	wantXferiSize   = 12
	wantXferiBuf    = 4
	wantXferiFrames = 8

	wantIocPVersion = 0x80044100
	wantIocHwRefine = 0xc25c4110
	wantIocHwParams = 0xc25c4111
	wantIocHwFree   = 0x4112
	wantIocSwParams = 0xc0684113
	wantIocStatus   = 0x806c4120
	wantIocPrepare  = 0x4140
	wantIocStart    = 0x4142
	wantIocDrop     = 0x4143
	wantIocResume   = 0x4147
	wantIocReadI    = 0x800c4151

	// Control interface (snd_ctl_*), shared by 386 and arm. snd_ctl_elem_value
	// is in layout_386_test.go and layout_arm_test.go.
	wantCtlElemIDSize   = 64
	wantCtlListSize     = 72
	wantCtlListPids     = 16
	wantCtlInfoSize     = 272
	wantCtlInfoValue    = 80
	wantCtlInfoReserved = 208
	wantCtlTLVSize      = 8

	wantIocCtlPVersion = 0x80045500
	wantIocCtlElemList = 0xc0485510
	wantIocCtlElemInfo = 0xc1105511
	wantIocCtlTLVRead  = 0xc008551a
)
