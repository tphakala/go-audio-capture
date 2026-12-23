# Platforms

| Platform | Architectures | Backend | Status |
|---|---|---|---|
| Linux | amd64, arm64, riscv64, loong64, 386, arm | ALSA via kernel ioctl (`/dev/snd`), no libasound | implemented |
| Windows | amd64, arm64 | WASAPI exclusive mode via hand-rolled COM | implemented |
| macOS | | CoreAudio/AudioToolbox via purego (still cgo-free) | planned |

Non-goals: playback, mobile platforms, full miniaudio parity, pro-audio latency.

## Linux

The backend talks to the ALSA PCM character devices under `/dev/snd` via kernel ioctls. This is `hw:`-level access only. `plug`, `dsnoop`, `dmix` and `default` are alsa-lib userspace plugins and are not available. That is deliberate: dsnoop's silent resampling is the failure this library exists to avoid, and `sysdefault` fails inside containers.

A device held by another application fails `Open` at once with `ErrDeviceInUse` instead of waiting for it.

### Containers

Opening a device needs its nodes from `/dev/snd`. `Devices` and the stable ids also need `/proc/asound`, which Docker hides by default even when `/dev/snd` is passed in. `Devices` then returns an error and a stable id fails with `ErrDeviceGone`, while a numeric `hw:card,device` still opens. A container without `/dev/snd` has nothing to capture from. `Devices` returns an empty list there when `/proc/asound` is hidden too; where the runtime leaves it visible, as rootless Podman does, `Devices` lists the cards of the host although none of them can be opened. Running a Docker container with `--security-opt systempaths=unconfined` makes `/proc/asound` visible, but it also lifts the protection Docker puts on other sensitive paths under `/proc` and `/sys`. Where a card number is enough, open by `hw:card,device` instead.

### Validation

The `snd-aloop` loopback uses the same kernel ioctl path as a physical card. It was tested at 48, 192 and 384 kHz S16 and at 48 kHz S32, verified by FFT: a 60 kHz tone at 384 kHz round-trips with all spectral energy above 24 kHz and zero xruns.

On real hardware the backend has captured from a 384 kHz AudioMoth, a ZOOM AMS-24 and a Focusrite Scarlett Solo 4th Gen, on amd64 and on arm64 (Raspberry Pi 4), including unplug, busy-device and forced-overrun tests.

### Architectures

| | Architectures | Hardware-validated |
|---|---|---|
| LP64 | `amd64`, `arm64`, `riscv64`, `loong64` | `amd64`, `arm64` |
| ILP32 | `386`, `arm` | both |

All are little-endian and use the generic `asm-generic/ioctl.h` encoding. `riscv64` and `loong64` build on the same C-verified LP64 layout and ioctl numbers as `amd64` and `arm64`.

The kernel's `snd_pcm_uframes_t` is a C `unsigned long`, so struct layouts and the size-encoded ioctl numbers differ between 64-bit and 32-bit builds. Both sets are pinned against `sound/asound.h` (the 32-bit set C-verified with `gcc -m32`) and asserted in the layout tests, with the ILP32 assertions run under `GOARCH=386`.

A 32-bit binary captured from a 384 kHz AudioMoth and a ZOOM AMS-24 through the kernel's 32-bit compat path, negotiating byte-for-byte identically to the 64-bit build.

The control interface's `snd_ctl_elem_value` differs on `arm` (712 bytes against 708 on `386`). That layout is derived from the kernel source and was checked live only through a `GOARCH=arm` binary on an aarch64 kernel, not on an armv7 kernel.

Any other `GOARCH` fails to build rather than silently emitting wrong ioctl numbers:

- big-endian targets, because the `snd_interval` flag bit-packing is little-endian only;
- the PowerPC and MIPS families, including `ppc64le` and `mips64le`, because they use an architecture-specific ioctl encoding.

## Windows

The backend talks to WASAPI through hand-rolled COM over `golang.org/x/sys/windows`, with no cgo and no third-party COM or audio dependency. It captures in exclusive mode only (`AUDCLNT_SHAREMODE_EXCLUSIVE`), the WASAPI equivalent of ALSA `hw:` access. Shared mode is deliberately unsupported, because the OS mixer resamples to the engine mix rate and converts the sample format. `AUDCLNT_STREAMFLAGS_AUTOCONVERTPCM` is never used.

`Config.Device` takes an endpoint id from `Devices`, or `""` / `"default"` for the default capture endpoint:

```go
s, err := capture.Open(capture.Config{
    Device:   "default",
    Rate:     48000,
    Channels: 2,
    Format:   capture.FormatS16LE,
})
```

The errors `Open` returns for a setting or a device limit:

- `*BadRateError`: the exact rate is unsupported. It carries the lowest and highest rate the endpoint takes, out of the standard rates and the rate of its default format.
- `*BadFormatError`: the channel count and sample format combination is unsupported. Exclusive endpoints commonly accept only specific layouts, such as stereo S16 but not mono.
- `*GeometryError`: the endpoint refuses every period and buffer length that `Open` tries.
- `ErrExclusiveNotAllowed`: exclusive access is disabled for the endpoint.
- `ErrAccessDenied`: the microphone privacy setting keeps the application off the device.

Exclusive-mode drivers also check the valid bits and the channel mask of a format, so `Open` tries the usual ones for the requested format and channel count, then those of the endpoint's default format, and for `FormatS16LE` with one or two channels also the plain header without either. None of this changes the rate, the channel count or the sample format. `FormatS32LE` is tried with 32, 24 and 20 valid bits and `FormatS243LE` with 24 and 20; `Negotiated().ValidBits` reports the match. An endpoint with an unusual layout may open only while its default format, set in the Sound control panel, shows that layout.

Capture is timer-driven, because an event-driven exclusive stream has a buffer of only two periods, mostly 20 ms, and loses audio whenever the reader is held up for longer. The buffer is 2 s by default, the longest that WASAPI allows, or as much as the driver takes ([details](usage.md#period-and-buffer-size)). `Read` asks for the next packet shortly before it is due and then in short steps, and `Close` ends its wait at once. When no frame arrives for a second `Read` also checks the endpoint: it returns `ErrDeviceGone` when the endpoint is invalidated or no longer active, and a `*StallError` after about 5 s without a frame, which includes a `Read` on a stream that was never started. A gap in the device position is counted in `Stream.Xruns()`; on a driver whose position does not move, `AUDCLNT_BUFFERFLAGS_DATA_DISCONTINUITY` counts instead. The backend does not measure yet how much audio a discontinuity lost: `Stream.LostFrames()` is always 0. `Stream.QueuedFrames()` is always 0 too. Delivered frames are kept equal to the device's own advance (the packet `devicePosition`), so drivers that re-present buffers do not over-deliver and high-rate streams do not silently drop.

### Validation

Earlier versions, whose capture was event-driven, were tested on a Sound Blaster ZxR (48 kHz) and a Solid State Logic SSL 2 MkII (48 and 192 kHz): captured duration matched wall-clock time with zero xruns and no gaps, including at 192 kHz. The timer-driven capture has not been tested on the drivers of these two. `*BadRateError` and `*BadFormatError` were confirmed on unsupported rates and channel layouts.

On the USB audio drivers that come with Windows 11 it was tested on a ZOOM AMS-24 (24 valid bits in 32, 44.1 to 96 kHz) and a 384 kHz AudioMoth, and on emulated USB Audio 1.0 and 2.0 devices with 2 to 10 channels, with packed 24-bit samples, and with 18, 20, 24 and 32 valid bits in 32. The emulated devices send a frame counter, and it arrives bit for bit and in channel order. A device unplugged while `Open` runs is reported as `ErrDeviceGone`.
