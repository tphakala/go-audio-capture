# AGENTS.md

Orientation for coding agents and automated reviewers working on this repository. README.md is the short introduction and `doc/` the user-facing reference (usage, device id formats, failure handling, gain controls, platforms, performance); this file is the map for changing and reviewing the code.

## What this is

`github.com/tphakala/go-audio-capture` (package `capture`) gives Go applications audio capture without cgo. It aims to:

1. **Build anywhere Go builds.** `CGO_ENABLED=0`, a static binary, no libasound, no C toolchain, no audio library to install on the target.
2. **Deliver exactly what the hardware captures.** The requested rate, channel count and sample format are negotiated with the device as is or `Open` fails with a typed error. No resampling, mixing or format conversion, so ultrasonic and high-rate capture stays intact.
3. **Survive the real world.** Consumers are typically long-running, unattended capture services. Every failure a device can produce (busy, unplugged, overrun, suspend, stall) is either recovered inside the library and counted, or surfaced as a specific typed error that tells the caller what to do next. A caller should never hang, never see an opaque errno, and never have to parse error strings.

It is capture-only. Post-processing (resampling, conversion, filtering) belongs in separate libraries.

| Platform | Backend | Status |
|---|---|---|
| Linux (LP64: amd64, arm64, riscv64, loong64; ILP32: 386, arm) | ALSA via raw kernel ioctls on `/dev/snd`, no libasound | implemented |
| Windows (amd64, arm64) | WASAPI exclusive mode via hand-rolled COM over `golang.org/x/sys/windows` | implemented |
| macOS | CoreAudio via purego | planned, not started |

Non-goals: playback, mobile, parity with general-purpose audio libraries, pro-audio latency.

### Hardware range

The target is any USB Audio Class capture device, from low-cost USB sound cards and USB microphones to studio audio interfaces, plus special hardware such as ultrasonic recorders. Devices differ a lot in what they accept: some offer one rate and one format only (the AudioMoth is S16 mono at 384 kHz only; the Scarlett Solo 4th Gen captures S32_LE 4-channel only), some reject period sizes that are not aligned the way the driver wants, some enumerate with no USB serial. Code must handle the narrow devices as well as the flexible ones, and must report an unsupported combination as a typed error rather than adapting to it. The library should support every type of capture device properly: a device whose native layouts it cannot open is a gap to fix, not a limit to accept.

Validated on real hardware so far: 384 kHz AudioMoth (ultrasonic), ZOOM AMS-24, Focusrite Scarlett Solo 4th Gen, and the `snd-aloop` loopback on Linux (amd64, arm64 on a Raspberry Pi 4, and 32-bit builds); Sound Blaster ZxR, Solid State Logic SSL 2 MkII, ZOOM AMS-24 and the AudioMoth on Windows.

### API stability

The public API is not stable before v1.0.0. Exported types, functions, struct fields and error types may change in any v0.x release when a cleaner design calls for it, and such a change ships as a minor version bump with a note in the release. Prefer the better API over compatibility: do not add deprecated aliases, compatibility shims or wrapper functions to keep an old signature working, and do not bend a design to avoid a breaking change. A changed signature still needs every caller in this repo updated, and a changed error type needs the failure-mode table, `doc/errors.md` and godoc updated with it.

The design rules below are not part of this: they are the library's contract and hold across every release.

## Design rules you must not break

These are the reason the library exists. A change that violates one is wrong even if tests pass.

1. **No silent conversion.** The requested rate, channel count and sample format are negotiated exactly or `Open` fails with a typed error (`*BadRateError`, `*BadFormatError`, `*ConfigError`). Never resample, up/down-mix, convert formats, or fall back to a "close enough" rate. `Stream.Negotiated` reports what the hardware actually agreed to. Buffering parameters (period size, period count, minimum buffer) are not audio conversion and may be adjusted to what the driver accepts, or raised to the Linux floor (1 ms period, 2 periods, 20 ms buffer), as long as `Negotiated` reports the result.
2. **No userspace audio layers.** Linux is `hw:`-level only: no `plug`, `dsnoop`, `dmix`, `default`. Windows is exclusive mode only: no shared mode, never `AUDCLNT_STREAMFLAGS_AUTOCONVERTPCM`.
3. **No cgo, ever.** Everything must build with `CGO_ENABLED=0`. The only runtime dependency is `golang.org/x/sys`. (`go-ruleguard/dsl` is lint-only, behind a build tag.)
4. **Typed, specific errors.** Errors name the failing ioctl or COM call and wrap errno/HRESULT. Map conditions to the sentinels in `errors.go` (`ErrClosed`, `ErrDeviceGone`, `ErrDeviceInUse`, `ErrDeviceStalled`, `ErrExclusiveNotAllowed`, `ErrAccessDenied`, `ErrCapabilitiesUnsupported`, `ErrControlNotFound`) so callers can use `errors.Is`/`errors.As`. Never surface an opaque "invalid argument".
5. **Stable device ids.** On Linux `DeviceInfo.ID` is derived from sysfs (USB serial, USB port, or `hw:CARD=<id>,DEV=<n>`), not the probe-order card index. `HWAddr` (`hw:N,D`) is display-only. A stable id is resolved on every `Open`/`SupportedRates*`/`Resolve` call, never cached, and re-verified after the device is opened. `OpenDevice` takes an already-resolved `DeviceInfo` and skips the search, but still re-verifies `ID` and `PortID` against live sysfs after the open. The one exception is a USB serial-form `ID` with no `PortID`: nothing read after the open tells same-serial twins apart, so `resolveDeviceInfo` falls back to the full search (`resolveForOpen`) on purpose, to keep the ambiguity check; do not remove it as a redundant enumeration. Ambiguity (two units with one serial) is an error, never a guess.
6. **ABI correctness over convenience.** `internal/alsa` mirrors `sound/asound.h`. Struct layouts and size-encoded ioctl numbers differ between LP64 and ILP32 and are pinned in layout tests; `snd_ctl_elem_value` also differs between 386 and arm. Unsupported GOARCHes (big-endian, PowerPC, MIPS) must fail to build via the `unsupported_GOARCH` sentinel in `abi_unsupported.go`, not compile with wrong numbers.
7. **Zero allocations in steady-state `Read`.** Both backends are allocation-free on the capture path; alloc tests guard this. Error paths may allocate.
8. **Concurrency contract.** `Read` is single-consumer and blocking. `Close` may be called from another goroutine and must unblock a parked `Read`, which then returns `ErrClosed`. A `Close` always wins over any other classification. No ioctl or COM call may run on a handle after it is closed.
9. **Never hang, never spin.** Every wait, retry and recovery loop is bounded or wakes on `Close`. A busy device fails `Open` at once rather than blocking until it is free.

## Failure modes: what the caller sees

This is the robustness contract. A change to any row is a behaviour change and needs a test through the relevant seam.

| Condition | Linux | Windows | What the caller should do |
|---|---|---|---|
| Malformed device id | `*BadDeviceError` | `*BadDeviceError` from `Open` and `SupportedRates*` for an id that Windows does not take for an endpoint id (it checks only the beginning, so one that was cut off is `ErrDeviceGone`), and for the id of a playback endpoint; `*DeviceNotFoundError` from `Resolve` | fix the configuration |
| Stable id matches no present device | `*DeviceNotFoundError` (unwraps to `ErrDeviceGone`) | `ErrDeviceGone` from `Open` and `SupportedRates*`; `*DeviceNotFoundError` (unwraps to `ErrDeviceGone`) from `Resolve` | wait for the device to reappear, then reopen |
| `/proc/asound/cards` missing and no capture node in `/dev/snd` (no ALSA, or a container without sound devices) | empty list and nil error from `Devices` | n/a | nothing, or poll again later |
| `/proc/asound/cards` missing while `/dev/snd` has a capture node (masked by Docker, or `CONFIG_SND_PROC_FS=n`) | the read error from `Devices`; `ErrDeviceGone` wrapping it from `Resolve`, and from `Open` and `SupportedRates*` with a stable id | n/a | expose `/proc/asound`, or open by `hw:N,D` |
| `DeviceInfo` given to `OpenDevice` no longer at its card (swapped, replugged elsewhere, stale) | `ErrDeviceGone` | `ErrDeviceGone` from the endpoint lookup | `Resolve` again, then reopen |
| Empty or inconsistent `DeviceInfo` given to `OpenDevice` | `*ConfigError` (empty `ID`), `*BadDeviceError` (fields disagree before the open; a wrong `Card` with a stable `ID` is `ErrDeviceGone` after it; `Card` is not used for a serial-form `ID` without `PortID`) | `*ConfigError` (empty `ID`) | pass a `DeviceInfo` from `Devices` or `Resolve` |
| Two units report the same serial | `*AmbiguousDeviceError` | n/a | pin one with a listed id |
| Non-negative period below 1 ms, fewer than 2 periods, or buffer below 20 ms requested | raised before negotiation; the device may still grant less; reported in `Negotiated` | n/a (fields ignored) | read `Negotiated` |
| Negative `PeriodFrames`, `Periods` or `BufferFrames`; or one of these, `Rate` or `Channels` above 2147483647 (`Channels` also in `SupportedRates*`) | `*ConfigError` | n/a (geometry fields ignored; `Rate` and `Channels` in the next row) | fix the configuration |
| `Rate` or `Channels` that does not fit the WASAPI format header (65535 bytes per frame, 4294967295 bytes per second; `Channels` also in `SupportedRates*`) | n/a | `*ConfigError` | fix the configuration |
| `BufferFrames` larger than the device allows | the largest period count it takes, reported in `Negotiated`; `*GeometryError` when that buffer cannot be allocated | n/a (field ignored) | read `Negotiated` |
| Rate not supported | `*BadRateError` (with the supported range) | `*BadRateError` | pick a supported rate (`SupportedRates`) |
| Channel/format combination not supported | `*BadFormatError` (with the accepted channel range) | `*BadFormatError` (no range) | pick another format or channel count |
| `FormatS24LE` requested | n/a | `*ConfigError` from `Open` and `SupportedRates*` (WASAPI has no layout with the 24 bits in the low bytes) | use `FormatS32LE` (24 bits in 32) or `FormatS243LE` (packed) |
| Period geometry refused (every refine passed and `HW_PARAMS` refused with `EINVAL`, or with `ENOMEM` when the buffer cannot be allocated; or no value near the requested period is attainable) | `*GeometryError` from `Open`; `SupportedRatesVerified` drops a rate refused with `EINVAL` and returns `ENOMEM` unchanged | n/a | pass other `PeriodFrames`/`Periods`/`BufferFrames` (the count asked for is the larger of `Periods` and what `BufferFrames` needs, so lower both for a smaller buffer), or another rate/format; on `ENOMEM` a smaller buffer, or retry later; `SupportedRatesVerified` lists the rates that commit at the default geometry |
| Device removed during `Open` or `SupportedRates*` | `ErrDeviceGone` (`ENODEV`, or `EBADFD`, `EIO` or `EPIPE` confirmed by a `PVERSION` probe, repeated every 10 ms for up to 100 ms while it answers; the errno itself when no probe confirms the removal; an `EIO` from opening the PCM node is returned at once, with no fd to probe) | `ErrDeviceGone` | wait for the device to reappear |
| Endpoint stays active but contradicts itself when `Open` or `SupportedRates*` asks again to confirm the rates or a refused format: it refuses a format it took, or takes its default format only after a refusal | n/a | the refusal of `IsFormatSupported` with its HRESULT, which fits no sentinel, instead of a range or list of rates that may be short or a `*BadFormatError` that may be wrong; when `Open` asks again because `Initialize` failed, the error of `Initialize` stands | try again; after a query, fall back to a static rate list |
| Device held by another application | `ErrDeviceInUse` at once from `Open` and `SupportedRates*` (a busy card that is not the resolved unit is `ErrDeviceGone`) | `ErrDeviceInUse` from `Open`; `SupportedRates*` answer as usual | retry later with backoff |
| Exclusive access disabled for the endpoint | n/a | `ErrExclusiveNotAllowed` from `Open` and `SupportedRates*` | user changes the endpoint setting |
| Access refused by the microphone privacy setting | n/a (a permission error on the device node wraps `EACCES`) | `ErrAccessDenied` from `Open`; `SupportedRates*` answer as usual | user changes the setting |
| Audio service not running | n/a | `ErrDeviceGone` from `Open`, `Start`, `Read` and `SupportedRates*` | wait for the service, then reopen |
| Overrun (consumer too slow, or the process was paused) | recovered inside `Read`, counted in `Xruns()`, length in `LostFrames()` | counted in `Xruns()`; `LostFrames()` stays 0 | nothing; watch the counter |
| System suspend/resume | resumed or re-prepared inside `Read`, counted, length in `LostFrames()` | n/a | nothing |
| Read stall (driver stops delivering, kernel read timeout `EIO`) | one restart inside `Read`, counted, length in `LostFrames()`; a second stall returns `*StallError` (`ErrDeviceStalled`); `ErrDeviceGone` instead when a `PVERSION` probe at that point shows the device gone | no restart: `*StallError` (`ErrDeviceStalled`) after about 5 s without a frame; `ErrDeviceGone` instead when `GetState` shows the endpoint no longer active | close and reopen; on `ErrDeviceGone`, close and wait for the device to reappear |
| Recovery keeps failing with no frames (9th recoverable failure in one gap) | `*StallError` (`ErrDeviceStalled`); `ErrDeviceGone` instead when a `PVERSION` probe at that point shows the device gone | n/a | close and reopen; on `ErrDeviceGone`, close and wait for the device to reappear |
| Device delivers fewer frames than its rate, with or without overruns in between (small period geometry, driver pointer runs slow), or stops delivering for longer than the tolerance plus one buffer and goes on without an errno | window of max(2 s, 20 buffers) of run time with a 10% tolerance plus one buffer and one period per stop: `*ShortfallError` (`ErrDeviceStalled`), which carries the negotiated geometry; `ErrDeviceGone` instead when a `PVERSION` probe at that point shows the device gone | not detected yet | close and reopen, with a larger `PeriodFrames`/`Periods` than the error carries if it repeats |
| Device unplugged mid-stream | `ErrDeviceGone`, including while `Read` is parked, when the device vanishes during a recovery burst, and when `Start` or a recovery ioctl fails while the driver is still disconnecting (`EBADFD`, `EIO` or `EPIPE`, probed as in the row for a removal during `Open`) | `ErrDeviceGone`, including while `Read` is parked: from `GetBuffer`, or from `GetState` after a wait that timed out or at the stall bound | close; wait for the device to reappear |
| `Close` from another goroutine | `ErrClosed` | `ErrClosed` | stop reading |
| No such control element (`Controls.Info`/`Get`/`Set`), or a name over 44 bytes or with a NUL | `*ControlNotFoundError` (unwraps to `ErrControlNotFound`), never `ErrDeviceGone` | n/a (`ErrCapabilitiesUnsupported`) | the element is not on this card; do not retire the device |
| Capture volume helper finds no element, or several | `*ControlNotFoundError{Pattern: true}`, `*AmbiguousControlError` | n/a (`ErrCapabilitiesUnsupported`) | leave the gain alone, or pick a `ControlID` |
| Control read-only, inactive, or write lock held by another file (`EPERM`) | `*ControlAccessError` (`Locked` for the lock) | n/a (`ErrCapabilitiesUnsupported`) | nothing to set, or retry later |
| Control value wrong count, out of range, off the kernel step rule, unsupported type (BYTES, IEC958, INTEGER64), or `EINVAL` from the driver | `*ControlValueError`; no write is issued except for the driver's own `EINVAL` | n/a (`ErrCapabilitiesUnsupported`) | pass a valid value |
| `OpenControls` on a stable id whose card is not the unit the `DeviceInfo` names (a numeric `hw:N,D` id is not verified), `ENODEV` or `ENOENT` with the card absent from `/proc/asound` on open, or a control call after unplug (`ENODEV`, or any failure followed by a `PVERSION` probe that fails with `ENODEV`; after any errno but `ENOENT` and `EPERM` the probe is repeated every 10 ms for up to 400 ms while it answers) | `ErrDeviceGone` | n/a (`ErrCapabilitiesUnsupported`) | close; `Resolve` again and wait for the device to reappear |
| `Controls` method after `Close` | `ErrClosed` | n/a (`ErrCapabilitiesUnsupported`) | stop using the handle |

Any error returned by `Read` leaves the stream unusable; the caller must `Close` it. Platform gaps in the Windows column are tracked in GitHub issues and should not be copied as intended behaviour.

## Layout

```
capture.go            Public types: Format, ParseFormat, DeviceInfo, USBInfo, RateSupport, Config
errors.go             Sentinel errors and typed error structs (shared by all platforms)
doc.go                Package godoc (keep in sync with README and doc/ when scope changes)
doc/                  User documentation linked from README; detail goes here, README stays short

devices_linux.go      Devices(): parses /proc/asound, builds DeviceInfo (procRoot/sysRoot/devSndRoot vars)
deviceid_linux.go     sysfs-derived stable ids, escaping, Resolve(), OpenDevice's resolveDeviceInfo, post-open re-verification
stream_linux.go       Open/OpenDevice/Stream on Linux; drives the `pcm` interface (openPCM seam); Read's
                      recovery budget and terminalError classification
stream_lost_linux.go  LostFrames: the estimate of the frames an overrun, suspend or stall lost
stream_queue_linux.go QueuedFrames: the estimate of the audio a Read left in the buffer
capabilities_linux.go SupportedRates (HW_REFINE only) and SupportedRatesVerified (HW_PARAMS probe)
capabilities_windows.go SupportedRates over IsFormatSupported; SupportedRatesVerified is the same query
                      (openRateEndpoint seam)
capabilities_other.go Stubs for the other platforms returning ErrCapabilitiesUnsupported
controls.go           Control types (ControlID, ControlInfo, enums), dB conversion, the step rule
controls_linux.go     OpenControls and Controls (ALSA control device; openCtl seam), capture volume helper
controls_other.go     Non-Linux stubs returning ErrCapabilitiesUnsupported

devices_windows.go    Devices() via WASAPI endpoint enumeration
stream_windows.go     Open/OpenDevice/Stream on Windows (openEndpoint seam)

internal/alsa/        Kernel ABI: hwparams/swparams/status structs, ioctl numbers, PCM (OpenPCM,
                      Negotiate, Start, ReadI, Recover, Status, Probe, Close), IsDeviceGone and
                      IsRecoverable errno sets, rate probing. abi_lp64.go / abi_ilp32.go pick
                      word-width types; abi_unsupported.go is the build guard. ctl.go/tlv.go: the control
                      interface (OpenCtl, List, Info, ReadValues, WriteValues, TLV, IsCtlGone)
                      and the dB TLV parser; abi_386.go/abi_arm.go pad snd_ctl_elem_value.
internal/wasapi/      COM vtables (com.go), enumeration, IAudioClient setup and format
                      negotiation (client.go, format.go), with the search over valid bits,
                      channel masks and header forms (findFormat) and the default-format
                      property (enumerate.go), HRESULT mapping (errors.go)
internal/samplerate/  The standard rates both backends ask a device for

cmd/gac-rec/          Debug recorder for hardware validation (-list, -d, -r, -c, -f, -t, -o, -p, -n, -b, -rates, -controls, -set, -capture-volume)
rules/rules.go        gocritic ruleguard matchers (build tag `ruleguard`, lint-only)
testdata/proc_asound/ Committed /proc/asound fixtures
```

Platform split is by filename suffix and build tags (`_linux.go`, `_windows.go`, `//go:build windows && (amd64 || arm64)`). The root package API is platform-neutral; when adding a public function, provide it on every platform (a stub returning a sentinel is fine, see `capabilities_other.go`).

## Linux kernel behaviour the code relies on

These explain code that otherwise looks odd. Check against `sound/core/pcm_native.c` and `pcm_lib.c` before changing the related code.

- A capture open without `O_NONBLOCK` sleeps while every substream is busy; with it the kernel returns `EBUSY`. `OpenPCM` always opens non-blocking and clears the flag with `fcntl` before `Negotiate`, because the read path takes its blocking mode from a copy of the flags that is refreshed only by `PREPARE`.
- A successful `RESUME` leaves the stream running, and `PREPARE` on a running stream fails with `EBUSY`, so `Recover` returns after a good resume.
- A read timeout (`EIO`) leaves the stream running, so stall recovery issues `DROP` before `PREPARE` and `START`.
- A reader parked in `READI_FRAMES` is woken with `EBADFD` when the PCM is disconnected; after the card disconnects every ioctl on the fd returns `ENODEV`. A `PVERSION` probe tells an unplug from an ordinary error. `Read`'s recovery cap (`stallError`) and the shortfall check use one probe; `EBADFD`, `EIO` and `EPIPE` from `Open`'s negotiation, the capability queries, `Start` and `Read`'s recovery go through `removalConfirmed`, and so does an `EBADFD` from a parked `READI_FRAMES` (its `EIO` and `EPIPE` are recovered as a stall and an overrun). Between `chip->shutdown` and `snd_card_disconnect` (`sound/usb/card.c`) snd-usb-audio fails `HW_PARAMS` and `PREPARE` with `EIO` (`snd_usb_lock_shutdown`) and `START` with `EBADFD` (`snd_usb_endpoint_start`), and the probe still answers. An open of the PCM node in that window fails with `EIO` (`snd_usb_pcm_open` through `snd_usb_autoresume`); there is no fd to probe, so `Open` and the queries return it as is. `START` also fails with `EPIPE` as soon as the USB core marks the device NOTATTACHED (`usb_submit_urb` returns `ENODEV`, which the endpoint code reports as `EPIPE`), before the driver's disconnect runs at all. So for those three errnos a probe that answers is repeated every 10 ms for up to 100 ms (`settleSleep`): the windows last only until in-flight `snd_usb_lock_shutdown` holders drop their references, or until the hub thread reaches the driver's disconnect, and an error no probe confirms is returned as is (`Read` adds the ioctl name to the bare errno of `READI_FRAMES`). `Close`'s own `DROP` also wakes a parked reader with `EBADFD`, which is why `s.closed` is checked first.
- The capture stop threshold is the buffer size, so an overrun stops the stream with `EPIPE` and is counted, instead of the hardware silently overwriting unread audio. With one period `avail_min` equals the stop threshold, and `snd_pcm_update_state` checks the stop threshold before it wakes the reader, so the stream is in XRUN on every wake-up and delivers nothing (measured on snd-aloop, which accepts 1 period; snd-usb-audio and HDA have `periods_min` 2). This is why `applyGeometryFloor` asks for at least 2 periods.
- `HW_REFINE` clears `rmask` at its end and applies constraints only to the parameters whose bit is set, so `refineAll` sets `Rmask` before every refine after the first; otherwise the kernel accepts an invalid pin unchecked. `HW_PARAMS` sets `rmask` itself.
- Interval bounds do not encode step rules (HDA: period bytes a multiple of 128), so a value inside the bounds can still be refused. `refineNear` asks the kernel for the nearest attainable period size and count, then pins and re-refines, instead of clamping into the bounds. With a minimum buffer (`Config.BufferFrames`) the count search takes the first attainable value at or above the target instead of the nearest: with the period size pinned the count is the only free dimension, and the kernel repeats its rules until the bounds stop moving (`constrain_params_by_rules`), so the up probe's lower bound is that value.
- `HW_PARAMS` resolves whatever is left open toward the smallest period time, never toward our target, so the period size and count are pinned before the commit. A failed `HW_PARAMS` resets the stream to OPEN and runs the driver's `hw_free`.
- Two `HW_PARAMS` errnos mean the geometry: `EINVAL`, and `ENOMEM`, which mostly means the ring cannot be allocated (`max_alloc_per_card`, a fixed preallocation that is too small, or the page allocator). `EBUSY`, `ENOSPC` (USB bandwidth), `ENODEV`, `EBADFD` and `EIO` say nothing about the geometry, so `Negotiate` does not turn them into a `*GeometryError`. `VerifyRate` returns `ENOMEM` instead of reading it as "rate not supported", because it can be temporary and would silently shorten the list.
- `HW_FREE` is accepted only in SETUP and PREPARED (`EBADFD` from OPEN) and returns the stream to OPEN. `VerifyRate` issues it after each successful commit so `SupportedRatesVerified` can probe every rate on one fd; the USB driver otherwise keeps the committed endpoint, which can limit the next rate refine.
- snd-usb-audio sizes capture URBs to under a period, down to one 125 us microframe at high speed with 12 queued; a host that misses microframes produces zero-length packets that advance nothing, so the hardware pointer runs slow with no xrun. This is why `applyGeometryFloor` raises the requested period to at least 1 ms.
- The ALSA core sees only the ring position and corrects at most one wrap per update; a driver that moves a whole buffer between updates (snd-aloop steps in jiffies) loses frames silently, and the jiffies check that would catch it runs only with xrun_debug. This is why `applyGeometryFloor` raises the requested buffer to at least 20 ms, by adding periods.
- A non-integer interval can come back from a refine with `openmin`/`openmax` set, where `Min`/`Max` are excluded values; `refineNear` steps over them.
- A driver's hardware pointer can advance slower than real time with no errno: `ReadI` keeps succeeding on a pointer that is already short and no xrun is raised (issue #27: snd-usb-audio capture URBs of one microframe for sub-millisecond periods; snd-aloop moving whole jiffies against a buffer of a few milliseconds). `Read` therefore counts captured frames against a monotonic clock (`checkShortfall`, clock seam `clockNow`). The window starts at the first successful read (a stream read without `Start` must not flag) and restarts after every evaluation. It holds run time only: a recovery ends the current run at the stop `breakPoint` found, with the frames unread there (`endRun`), and the next run opens at the second successful read, because the first one also waited for the device to start. A run without a known stop (a stall, an unusable stamp, a failed `STATUS`, a suspend after an overrun) is dropped and the earlier ones stay, so a short device is not reported when every run ends that way, or when it gets one read between stops. Each known stop adds a period of slack, because the unread count there can be up to a period old (`snd_pcm_do_suspend` does not update the pointer, and an overrun is stamped when the driver reports it); every run can therefore hide that period plus the frames that waited when it opened, and a 0.65 device is missed when every run is shorter than about 5 times the two together: 5 periods when the ring is empty as the run opens, which takes a buffer of 2 or 3 periods, and more when frames wait: somewhat larger buffers when the consumer reads less than a period at a time, any buffer when it is still behind. The window is max(2 s, 20 buffers) long, so the buffer's worth of frames that can sit unread stays at or under half the 10% tolerance, so a 540 ms buffer makes it 10.8 s; arithmetic is int64 because a 32-bit `int` cannot hold elapsed ns times rate. A delivery gap that ends with no errno counts as well when it outlasts the tolerance plus one buffer. That is mostly reachable on v6.1 and older, where the read timeout is at least 10 s; on v6.4 and later it is 1.1 buffers (at least 100 ms), so such a gap usually ends in `EIO` and is recovered, which drops the run.
- A signal ends the wait inside `READI_FRAMES`, and the frames already copied are returned as a short success (`__snd_pcm_lib_xfer`). When that signal stops or freezes the process, the success arrives only after the pause, with the stream already in XRUN. So the loss estimate counts from the entry of a read, never from its return, and so do the windows of `checkShortfall`: the next read fails with `EPIPE`, and the run ends at the stop, so none includes the rest of the pause.
- In XRUN and SUSPENDED, `STATUS` gives the unread count and `trigger_tstamp` frozen at the stop, which is where `LostFrames` counts from; `DELAY` and `HWSYNC` fail there (`EPIPE` and `ESTRPIPE`). A suspend also suspends a stream that is already in XRUN and stamps it again (`snd_pcm_post_suspend`); `suspended_state` tells the two apart, and `PCM.Status` then reports no stop time. On a RUNNING stream `STATUS` updates the pointer first and can raise the overrun itself, so a stall is not asked.
- `trigger_tstamp` is wall-clock time unless `SW_PARAMS` states protocol 2.0.12 or later and `tstamp_type` 1 (MONOTONIC); `proto` has no other effect. HDA keeps the START stamp at a stop on v5.10 and v6.1. `isStop` therefore accepts a stamp only between the last point the stream was known to run and now, and the estimate counts from that point otherwise (`Stream.last`: the entry of the last successful read, or the end of the last counted gap when that is later, so that no moment is counted twice; before the first read, the moment the ring can first be full, see `originAt`).
- `CLOCK_MONOTONIC` stops in system suspend, so the estimate adds the growth of `CLOCK_BOOTTIME` over it (`sleepTime`).
- No source that needs no ioctl gives the ring level on every target platform: the status mmap exists only on x86, PPC and Alpha, not on arm, arm64, riscv64 or loong64 (`pcm_native.c`), `snd_xferi` carries only the frame count, and `STATUS`, `DELAY`, `HWSYNC` and `SYNC_PTR` with the HWSYNC flag update the pointer and can raise a due overrun. A blocking `READI_FRAMES` copies until every requested frame is in and waits only once the ring is empty (`__snd_pcm_lib_xfer`), so a read that waited returns soon after its last frame arrived. `QueuedFrames` is therefore a lower envelope of return times on `CLOCK_MONOTONIC_RAW` (NTP does not slew it; `noteQueue`), taken from `STATUS` at the first read of each epoch (the first read, or the first after a recovery, where `countLost` already asks), with a 1000 ppm creep that rises to 5% after 30 s of reported backlog, clamped to the buffer. A read of at most the buffer on a stream that was never started waits until `wait_for_avail` times out with `EIO`, and the stall recovery starts it.
- `struct snd_pcm_status` is 152 bytes on LP64 and 108 in the time32 form used on ILP32, which kernels before and after 5.6 accept; the size is encoded in the ioctl number.
- Control fds (`/dev/snd/controlC*`) have their own errno meanings (`sound/core/control.c`): `ENOENT` is "no element with that id", `ENXIO` from `TLV_READ` is "element has no readable TLV", so `alsa.IsDeviceGone` must not classify them. After `snd_card_disconnect` swaps the file operations every ioctl returns `ENODEV` (`init.c`, `snd_shutdown_f_ops`); `PVERSION` on a live control fd is a bare `put_user` that never fails and never returns `EBADFD`, so `ENODEV` from the probe tells an unplug from an element error. It answers until `snd_card_disconnect`, though, and what a call returns before that depends on the driver and the host controller: snd-usb-audio gives `EIO` once `chip->shutdown` is set (`snd_usb_lock_shutdown`), and before that the status of the failed transfer, which can be `EPROTO`, `EILSEQ`, `ETIME` or `EPIPE` (the kernel's `usb/error-codes.rst`) and which UAC1 turns into `EINVAL` (`sound/usb/mixer.c`). So `classify` repeats the probe (`settleProbe`) after every errno but `ENOENT` and `EPERM`, the control core's own answers, and for up to 400 ms (`ctlSettleWaits`) instead of the 100 ms of the PCM paths: a transfer fails as soon as the device is gone, but behind a hub the kernel learns of it only from the hub's status endpoint, which high-speed hubs usually have polled every 256 ms (`bInterval` 12; by specification, not measured). A `Set` that finds the element's value in the driver's cache returns success although the transfer failed (`mixer_ctl_feature_put` ignores the result), and no probe can show that.
- A nonzero numid wins over the name tuple in a control lookup, numids are assigned in creation order per card instance, and names compare as 44 bytes (`strncmp`), so a stored numid can name another element and a longer name sent truncated matches whatever shares its first 44 bytes. Requests therefore always carry numid 0 and the tuple; a name over 44 bytes is rejected before the ioctl.
- The kernel validates a driver element's written value (range, and `value % step == 0` computed unsigned on the value itself, not on `value - min`) only with `CONFIG_SND_CTL_INPUT_VALIDATION`; user-created elements are always validated. `Controls.Set` validates against `ELEM_INFO` itself with the same rule. `ELEM_WRITE` returns 0 whether or not the value changed.
- `TLV_READ` copies the item after the 8-byte header and never writes the header's length back, so the size comes from the item's own length word. `snd_ctl_elem_value` is 1224 bytes on LP64, 708 on i386 (and 32-bit x86 processes on an x86_64 kernel) and 712 on ARM EABI (and on 64-bit non-x86 kernels through `control_compat.c`), because its union holds a `long long`; ELEM_READ and ELEM_WRITE encode that size, so a wrong value fails with `ENOTTY`.

## WASAPI behaviour the code relies on

- In exclusive mode `IsFormatSupported` compares the container, `wValidBitsPerSample` and `dwChannelMask` as well as the rate and channel count, and refuses a mismatch with `AUDCLNT_E_UNSUPPORTED_FORMAT`. Some drivers take several masks for one or two channels (the HDA class driver takes 0 and 0x3 for stereo), others only one. An endpoint with 24 valid bits in 32 refuses 32 valid bits, and one with more than two channels takes only the mask it declares: 0 when it declares no speaker positions, and then no other. `findFormat` therefore asks for the same rate, channel count and container in several spellings, and uses the accepted header for `Initialize` as well. `E_INVALIDARG` counts as a refusal too: its documented cause is a bad share mode, which is constant here, so it can only be about the format. Any other failure HRESULT ends the search and is classified.
- `usbaudio.sys` turns the 5.1 channel config 0x3F of a USB descriptor into the mask 0x60F and refuses 0x3F, so a mask cannot be derived from the channel count alone.
- `PKEY_AudioEngine_DeviceFormat` shows a layout the driver takes, but it is the "Default Format" the user can change in the Sound control panel. It is asked only after the usual layouts, so that an endpoint that takes a usual layout opens the same whatever the setting is. The value can be an 18-byte `WAVEFORMATEX`. Its rate is asked for along with the standard ones, because a device with one rate of its own has that as the default.
- While an endpoint is being unplugged the driver refuses every format, its own default format included, although `GetState` still says active and `Activate` still succeeds (measured for 42 to 59 ms). `Initialize` can fail with `AUDCLNT_E_UNSUPPORTED_FORMAT` or `HRESULT_FROM_WIN32(ERROR_BUSY)` (0x800700AA) in that window, right after the endpoint took the header. Before a `*BadFormatError`, a `*BadRateError`, a list of rates or an `Initialize` failure that fits no sentinel is returned, the endpoint is therefore asked again for the last format it took, or for its default format when it took none, and while it refuses that its state is checked every 10 ms for up to 200 ms (`stillTakes`). An endpoint that refuses what it takes may have refused some of the rates for the same reason, so when it stays active the call fails with the HRESULT instead of a rate range or list that may be short. A `*BadFormatError` stands when the endpoint takes its default format at once, or stays active for the 200 ms while it refuses that or has none (`confirmRefusal`). The unplug is the only cause of such a refusal seen so far: an endpoint that is being plugged in, or that another process opens and closes all the time, answers in full.
- `IsFormatSupported` answers as usual while another process holds the endpoint in exclusive mode, and does not disturb that capture. It also answers with the microphone privacy setting off, where only `Initialize` is refused; with exclusive access disabled it returns `AUDCLNT_E_EXCLUSIVE_MODE_NOT_ALLOWED` itself.
- The rate queries commit nothing, unlike `SupportedRatesVerified` on Linux. On `usbaudio.sys` an `Initialize` right after an initialized client was released fails with `AUDCLNT_E_DEVICE_IN_USE` in 1 to 2 of 10 tries although nobody holds the endpoint, so a sweep of commits would drop rates at random. Every rate `IsFormatSupported` accepted did initialize on the devices measured.

## Testing approach

Tests run without audio hardware, except a few on Windows that call a real endpoint (see there). Each layer has an injection seam:

- `internal/alsa`: `PCM` holds an `ioctlFunc`; tests construct it with `newPCM(fd, fake)`. `fakeKernel` in `lifecycle_test.go` models the PCM state machine so a test cannot claim a recovery the kernel would refuse; `fakeRateDevice` and `fakeCommitDevice` (`rates_test.go`) cover negotiation; `fakeStepDevice` (`geometry_test.go`) models narrowing refines, `rmask`, a period-bytes step rule, a buffer cap, a discrete period-count list and a channel range, and `fakeStatefulRateDevice` models OPEN/SETUP with `HW_FREE`. Fakes must narrow intervals the way the kernel does (`narrowInterval`); a fake that overwrites a pinned interval would let a wrong pin pass. `fakeCtlKernel` (`ctl_test.go`) models the control device: numid-then-tuple lookup with a 44-byte name compare, `ENOENT`/`EPERM`/`ENXIO`/`ENOMEM`, TLV copied without rewriting the header length, `ENODEV` once disconnected, `ENOTTY` for an unknown request number, and range and step checks only for user elements or when `validate` is set. `sysOpen`, `sysSetNonblock` and `resumeSleep` are package seams for the open flags and the RESUME retry wait.
- Root package, Linux: package-level function vars `openPCM` (stream), `openRatePCM` (capabilities), `openCtl` (controls), `settleSleep` (the wait between removal probes), and `clockNow` (the clocks of the shortfall check, the loss estimate and the queue estimate; a fake one drives all three, so no test sleeps) are swapped for fakes (`fakePCM` in `stream_linux_test.go`, which counts `Status` calls and reports `avail` as the unread count, `ringPCM` in `stream_lost_linux_test.go`, which models the ring of the negotiated geometry on the fake clock, can run at a device rate off the nominal one (`rateOffset`), start capturing late (`startLag`) and keep a stale pointer in a suspend (`stepped`), and models the timeout of a read before `Start`, `fakeCtl` in `controls_linux_test.go`; lifecycle and recovery-budget cases in `stream_lifecycle_linux_test.go`).
- Device identity: `devicesFrom(procDir, sysDir)` takes roots; `deviceid_fixture_linux_test.go` builds throwaway `/proc/asound` and `/sys` trees with symlinks under `t.TempDir()` (sysfs symlinks cannot be committed).
- Windows: the vars `openEndpoint` in `stream_windows.go` and `openRateEndpoint` in `capabilities_windows.go`; WASAPI fill and format logic are tested directly. In `internal/wasapi` the seams are the `Client` fields `getPacketFn`, `releaseFn` and `stateFn`, the vars `waitEvents` and `clockNow`, and the `streamInitializer` and `formatProber` interfaces, which `formatOpener` combines (`fakeEndpoint` in `find_format_test.go` fails a test when the format search asks for another channel count, container or sample type; `settleSleep`, the wait between the checks of a refusal, is a method of `formatProber`). Do not fake COM objects with `windows.NewCallback`: out parameters live on the goroutine stack, which a callback can move. `TestDevicesIntegration`, `TestSupportedRatesRejectsBadID`, `TestResolveDeviceByID`, `TestCloseWaitsForFormatSearch` and `TestSupportedRatesYieldsToReadAndClose` therefore call real ones and skip where they cannot, as on GitHub's runners. After a change to a GUID, a vtable index, the endpoint lookup or the locking of `Client`, run them on a Windows machine with a playback and a capture endpoint; a green CI run does not cover them.
- Layout tests (`layout_lp64_test.go`, `layout_ilp32_test.go`) assert C-verified struct sizes, offsets and ioctl numbers. ILP32 assertions only execute under `GOARCH=386`. The i386 numbers are an oracle for arm except `snd_ctl_elem_value`, which has its own `layout_386_test.go` and `layout_arm_test.go`; `GOARCH=386` does not execute the arm one. Check arm by cross-compiling the test binary (`GOARCH=arm go test -c`) and running it on a Raspberry Pi with an aarch64 kernel that runs 32-bit processes (it exercises `control_compat.c`'s 712-byte struct), or on an armv7 kernel.
- Hardware tests on Linux are opt-in: `GAC_HW_TEST=hw:1,0 go test -run TestHardwareSupportedRates -v` and `GAC_HW_CTL_TEST=hw:1,0 go test -run TestHardwareControls -v` (lists and reads every control, and an `ENOTTY` anywhere means a layout is wrong; `GAC_HW_CTL_WRITE=1` also writes one element its current value). They never run in CI.

New behaviour gets a test through the relevant seam. Bug fixes get a regression test that fails before the fix. A test must be able to fail: check that the assertion would break if the fixed line were reverted, and avoid fixtures where every path produces the same result.

Failure modes can be reproduced on real Linux hardware with `cmd/gac-rec`: hold a device with one `gac-rec` and open it with another (busy), write the USB port id to `/sys/bus/usb/drivers/usb/unbind` while capturing (unplug, then `bind` to restore), or `SIGSTOP` the recorder for longer than the buffer and `SIGCONT` it (overrun; `gac-rec`'s `lost:` line then shows whether delivered plus lost frames match wall time).

## Commands

Go 1.27 and the newest golangci-lint release (pinned in CI). Tasks are in `Taskfile.yml`.

The project targets the latest stable Go release and the latest tooling, not the oldest version that still works:

- `go.mod` and CI track the newest Go minor release. CI's `go-version: '1.27'` resolves to the newest patch on every run; when a new minor ships, bump `go.mod`, `GO_VERSION` in `.github/workflows/ci.yml`, the `go-version` in `govulncheck.yml` and `GOLANGCI_LINT_VERSION` together.
- golangci-lint must match the Go compiler in use: a release built with an older Go cannot read the newer compiler's export data, so every move to a new Go release needs a linter update too. Beyond that, always use the newest golangci-lint release. Its only pin is `GOLANGCI_LINT_VERSION` in `ci.yml`; do not write the version number into this file or other docs. Bump it by hand when a release ships (Dependabot does not see that string), and fix any new findings in the same change rather than disabling the linter.
- Dependabot keeps Go module dependencies and GitHub Actions current; merge its PRs once CI passes.
- New and changed code uses current language and standard library features where they make it simpler (`go fix -diff ./...`, also with `GOOS=windows`, lists older idioms the modernizers would replace). Do not add shims or build tags for older Go releases.

```
task check        # full local gate: cross-builds (amd64/arm64/arm/386/riscv64/loong64, CGO off),
                  # vet (4 arches, and darwin and windows/386 for the stubs), golangci-lint, gofmt, race tests, GOARCH=386 test run
task test:race    # go test -race ./...
task test:ilp32   # whole suite as 386 binaries (needs 32-bit exec on an x86_64 host)
task lint
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build ./...   # Windows cross-compile check
GOOS=windows golangci-lint run ./...                     # lint Windows-tagged files
```

Run `task check` before pushing. Linux-only tooling does not compile or lint the `_windows.go` files, so after touching anything Windows-side also run the Windows build and lint above. CI additionally verifies that `s390x` and `ppc64le` builds fail at the guard sentinel.

## Conventions

- Lint config is `.golangci.yaml` (gocritic with ruleguard, revive, errorlint, exhaustive with `default` counting as exhaustive, gocognit 50). Use `errors.New` for constant messages, not `fmt.Errorf`.
- Error strings are prefixed `capture:` in the root package, `alsa:` and `wasapi:` in the internal packages. Wrap with `%w`.
- Comments explain why (kernel or WASAPI behaviour, the failure being avoided), and name the ioctl, struct or COM call involved. Match the existing density.
- Errno and HRESULT sets that classify errors live in one place each (`alsa.IsDeviceGone`, `alsa.IsRecoverable`, `hresultError.Unwrap`, and `alsa.IsCtlGone` for control fds, where `ENOENT` and `ENXIO` are element errors; `removalConfirmed` holds the three a removal in progress can produce on a PCM, probed until the device shows gone or the settle bound passes, and `Controls.classify` the two on a control fd that no removal produces); extend those rather than adding a second list.
- Behaviour that exists on one platform only is documented as such ("On Linux ...") in README, `doc/`, godoc and here.
- Adding a sample format touches: `Format` constants and `ParseFormat`/`String`/`BytesPerSample`/`IsFloat` in `capture.go`, the ALSA format mapping in `internal/alsa`, the WASAPI `SampleFormat` mapping and its `validBits` list in `internal/wasapi/format.go` (or an explicit `*ConfigError` rejection), `cmd/gac-rec` WAV header handling, tests on each side, and the "Sample formats" section of `doc/usage.md`.
- Adding a Linux architecture means verifying the layout against `sound/asound.h` in C, adding the GOARCH to the `abi_*.go` build tags and layout test tags, adding a cross-build to `Taskfile.yml` and CI, and updating `doc/platforms.md`.
- Commits follow Conventional Commits with a scope: `feat(alsa): ...`, `fix(wasapi): ...`, `docs: ...`.
- Text style: no em or en dashes anywhere (code, comments, docs, commit messages); use commas, colons, parentheses or a plain hyphen.

## Review guidance

For CodeRabbit, Copilot and human reviewers. Rate findings on what a caller of the library would see.

Flag these, they are real defects here:

- Any break of the design rules above, including a "helpful" fallback: a substituted rate, a converted format, a retry against `default`/`plug`, shared-mode WASAPI.
- A path where `Open`, `Start` or `Read` can block forever, or a retry or recovery loop with no bound and no `Close` wake-up.
- An ioctl or COM call that can run after `Close` has released the handle, or a `Close` that does not unblock a parked `Read`.
- A new error path that returns a raw errno, HRESULT or `fmt.Errorf` string where a sentinel or typed error from the table above applies, or an error mapped to the wrong sentinel (an unplug reported as a stall, a close reported as a device loss).
- A control write that skips validation against `ELEM_INFO`, a caller-supplied numeric id sent to the kernel instead of the name tuple, or `alsa.IsDeviceGone` used on a control ioctl error.
- An allocation on the steady-state `Read` path.
- An ioctl added to the steady-state `Read` path, or a `STATUS`, `DELAY` or `HWSYNC` on a running stream outside the first read of an epoch.
- An ioctl struct or number change without a matching layout test update for both LP64 and ILP32.
- A test that cannot fail on the behaviour it names, or a doc sentence that is false for some platform.

Intentional, do not flag:

- `unsafe.Pointer` conversions when passing structs to ioctls and COM vtables; layouts are pinned by the layout tests.
- Package-level function variables (`openPCM`, `openRatePCM`, `openCtl`, `openEndpoint`, `openRateEndpoint`, `waitEvents`, `clockNow`, `settleSleep`, `sysOpen`, `sysSetNonblock`, `resumeSleep`) used as test seams.
- Ignored errors from best-effort cleanup (`_ = p.Close()` on an error path, `Close`'s `DROP`).
- Mutexes that are never held across a blocking syscall; `Close` coordinates through the in-flight count instead.
- Magic numbers in `internal/alsa` and `internal/wasapi` that mirror kernel or Windows headers.
- The absence of resampling, channel mixing or format conversion helpers.
- Typed errors that duplicate their internal counterparts (`alsa.BadRateError` and `capture.BadRateError`); the root package keeps callers from importing internal packages.
- Breaking changes to the exported API before v1.0.0 (see API stability), and the absence of deprecated aliases or shims for the old form.

## Things that do not belong in the repo

- Raw captures (`*.wav`, `*.raw`, `/testdata/captures/`): may contain LAN details. Commit only scrubbed fixtures under `testdata/`.
- Editor and agent state (`.serena/`, `.claude/`, `.codegraph/`) and build outputs (`*.test`, `*.exe`).
