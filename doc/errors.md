# Failure handling

Every failure is either recovered inside `Read` and counted in `Stream.Xruns()` (on Linux `Stream.LostFrames()` says how much audio that cost), or returned as a specific error that tells the caller what to do. Anything `Read` returns as an error leaves the stream unusable: `Close` it, and open a new one when appropriate.

| Condition | Error | What to do |
|---|---|---|
| Rate not supported | `*BadRateError` (carries the supported range) | pick a supported rate; `SupportedRates` lists them on Linux |
| Channel count or sample format not supported | `*BadFormatError` (Linux: carries the accepted channel range) | pick another layout |
| `FormatS24LE` requested (Windows, which has no such layout) | `*ConfigError` | use `FormatS32LE` (24 bits in 32) or `FormatS243LE` (packed) |
| Period geometry refused (Linux) | `*GeometryError` from `Open` (wraps the driver's errno; `ENOMEM` when the buffer cannot be allocated); `SupportedRatesVerified` returns that `ENOMEM` unchanged | pass other `PeriodFrames`/`Periods`/`BufferFrames` (the count asked for is the larger of `Periods` and what `BufferFrames` needs, so lower both for a smaller buffer), or another rate or format; on `ENOMEM` a smaller buffer, or retry later; `SupportedRatesVerified` lists the rates that commit at the default geometry |
| Non-negative period below 1 ms, fewer than 2 periods, or buffer below 20 ms requested (Linux) | none: raised before negotiation; the device may still grant less, and `Negotiated` reports the result | read `Negotiated` |
| Negative `PeriodFrames`, `Periods` or `BufferFrames`, or one of these, `Rate` or `Channels` above 2147483647 (Linux; `Channels` also in `SupportedRates` and `SupportedRatesVerified`) | `*ConfigError` | fix the configuration |
| `Rate` or `Channels` too large for the WASAPI format header (Windows; at most 65535 bytes per frame and 4294967295 bytes per second) | `*ConfigError` | fix the configuration |
| `BufferFrames` larger than the device allows (Linux) | none: `Open` uses the largest period count the device takes, and `Negotiated` reports the result; `*GeometryError` when that buffer cannot be allocated | read `Negotiated` |
| Device held by another application | `ErrDeviceInUse`, returned at once (on Linux, a busy card that is no longer the unit a stable id resolved to is `ErrDeviceGone`) | retry later with a backoff |
| Exclusive access disabled for the endpoint (Windows) | `ErrExclusiveNotAllowed` | the user changes the endpoint setting |
| Microphone access turned off in the privacy settings (Windows) | `ErrAccessDenied` | the user changes the setting |
| Audio service not running (Windows) | `ErrDeviceGone` from `Open`, `Start` and `Read` | wait for the service, then reopen |
| No ALSA on the host, or a container with neither sound devices nor `/proc/asound` (Linux) | none: `Devices` returns an empty list | nothing, or poll again later |
| Capture nodes in `/dev/snd` but `/proc/asound` hidden or missing, as in a Docker container given `/dev/snd` (Linux) | the read error from `Devices`; `ErrDeviceGone` wrapping it from `Resolve`, and from `Open` with a stable id | expose `/proc/asound`, or open by `hw:card,device` ([containers](platforms.md#containers)) |
| Configured device not attached, or the `DeviceInfo` passed to `OpenDevice` no longer names the card it was resolved to (Linux) | `ErrDeviceGone` (`*DeviceNotFoundError`, which unwraps to it, for a stable id on Linux and from `Resolve` on both platforms) | wait for it to reappear (`Resolve` again), then open |
| Device unplugged while `Open` runs (Windows) | `ErrDeviceGone`. A driver can refuse every format shortly before the device disappears, so an `Open` about to fail checks for that first, which can take 0.2 s longer | wait for the device to reappear, then reopen |
| `DeviceInfo` passed to `OpenDevice` is empty or inconsistent | `*ConfigError` (empty `ID`), `*BadDeviceError` (on Linux, fields that disagree before the open; a wrong `Card` with a stable `ID` is `ErrDeviceGone` after it; `Card` is not used for a serial-form `ID` without `PortID`) | pass a `DeviceInfo` from `Devices` or `Resolve` |
| No such control, or no capture volume on the device (Linux; `OpenControls` and `Controls` elsewhere return `ErrCapabilitiesUnsupported`) | `*ControlNotFoundError` (`ErrControlNotFound`) | leave the gain alone, or pick another control |
| Several controls match the capture volume rule (Linux) | `*AmbiguousControlError` | choose one from `List` and use `Set` |
| Control read-only, inactive or write-locked by another application (Linux) | `*ControlAccessError` | nothing to set, or retry later if `Locked` |
| Control value out of range, wrong count, off the step rule, unsupported type, or refused by the driver (Linux) | `*ControlValueError` (nothing written unless the driver refused) | pass a valid value |
| Card unplugged during `OpenControls` or a control call, or a stable id's card swapped (Linux) | `ErrDeviceGone` ([see below](#unplug-during-a-call-linux) for a card that is still disconnecting) | close, wait for the device to reappear |
| `Controls` used after `Close` (Linux) | `ErrClosed` | stop using it |
| Two identical units with one serial (Linux) | `*AmbiguousDeviceError` | configure one of the listed ids |
| Overrun: consumer too slow, or the process was paused for longer than the buffer | none: recovered and counted in `Xruns()`, on Linux with its length in `LostFrames()` | watch the counter |
| System suspend and resume (Linux) | none: recovered and counted, with its length in `LostFrames()` | nothing |
| Driver stops delivering audio (Linux) | one restart, counted, with its length in `LostFrames()`; if it happens again, `*StallError` (`ErrDeviceStalled`; `ErrDeviceGone` instead if the device turns out to be gone) | close and reopen; on `ErrDeviceGone`, close and wait for the device to reappear |
| No audio for about 5 s from a device that is still present (Windows) | `*StallError` (`ErrDeviceStalled`) | close and reopen |
| Recovery keeps failing with no audio (Linux) | `*StallError` (`ErrDeviceStalled`; `ErrDeviceGone` instead if the device turns out to be gone) | close and reopen; on `ErrDeviceGone`, close and wait for the device to reappear |
| Device delivers fewer frames than its rate, with or without overruns in between (Linux; some small period geometries make the driver's pointer run slow), or stops delivering for longer than the tolerance plus one buffer and goes on without an error | `*ShortfallError` (carries the negotiated geometry; `ErrDeviceStalled`; `ErrDeviceGone` instead if the device turns out to be gone), checked over at least 2 s and 20 buffers of the time the device ran, 10% tolerance plus one buffer and one period per overrun or suspend | close and reopen, with a larger `PeriodFrames`/`Periods` than the error carries if it repeats |
| Device unplugged during capture | `ErrDeviceGone` (Linux: [see below](#unplug-during-a-call-linux)) | close, wait for the device to reappear |
| `Close` called from another goroutine | `ErrClosed` | stop reading |

## Recovery inside Read (Linux)

Overruns, resumes after a system suspend and restarted stalls are recovered without returning to the caller. Recovery is bounded per `Read` call: a repeated stall, or a ninth recoverable failure after 8 recoveries without any frames delivered, returns a `*StallError`, unless a probe at that point finds the device gone, in which case it returns `ErrDeviceGone`.

`Stream.LostFrames()` is the running total of frames these gaps cost, suspended time included ([how to use it](usage.md#lost-frames-linux)). It is an estimate from the sample rate and the kernel's timestamps. It can be too low, usually by at most one buffer for a gap, when it is not known when capture stopped (a stall, a driver that does not report it, a suspend that follows an overrun) or when the process is paused while `Read` counts. After a suspend on a device that resumes in place, the frames still in the buffer are delivered first, so the loss sits up to one buffer later than reported.

`Read` also compares the frames the device captures with the time it runs and returns a `*ShortfallError` when they are markedly fewer than its rate implies. A slow device causes that, and so does a gap in delivery that ends without an error and lasts longer than 10% of the window plus one buffer. The window is at least 2 s and 20 buffers long, so a 540 ms buffer makes it 10.8 s. It counts only the time the device ran: overruns and suspends do not restart it, and the time they took is left out, so a slow device that also overruns is still found, with two limits. The time since the previous stop is dropped when capture ends in a read timeout, in an overrun the driver does not report the time of, or in a suspend that follows an overrun, and the first `Read` after a recovery is never counted, so a device that is stopped like that, or after every `Read`, every time is not reported. Every stop also makes the check less strict, by one period plus the audio already waiting when counting starts again. A slow device that stops again every time before it falls behind by more than that and 10 to 15% of the time it ran (the tolerance and a share of the buffer) is not reported either: no error while `Xruns()` keeps rising does not prove that the device keeps its rate. `*StallError` and `*ShortfallError` both match `errors.Is(err, capture.ErrDeviceStalled)`.

## Unplug during a call (Linux)

`Open`, `Start`, `Read`, the rate queries and the control calls return `ErrDeviceGone` for a device unplugged while they run, including while `Read` is parked or restarts the stream. Before a USB driver has finished disconnecting the device, a call can fail with a raw errno instead of `ErrDeviceGone`. In `Open`'s negotiation, `Start`, `Read`'s stream restart and the rate queries, an `EBADFD`, `EIO` or `EPIPE` is checked again every 10 ms for up to 100 ms, and the call returns `ErrDeviceGone` once the device is gone, or the error it got when the driver has not finished by then. A control call does the same for up to 400 ms, because behind a USB hub the kernel can learn of an unplug that late, and for every error from the kernel except a missing control and a denied access. A genuine failure therefore takes about 0.4 s longer to return, unless `Close` ends the wait. An open of the device node that fails with `EIO` while the driver disconnects is returned at once. A read that fails with `EIO` or `EPIPE` is recovered as described above, and the recovery cap checks once.

A control call can also succeed on a card that is already unplugged, until the driver has finished disconnecting it. The USB driver caches control values and does not report every failed write, on a connected card either, so `Set` and `SetCaptureVolumePercent` can return nil although some or all values were not written. `Get` then usually returns the old value or fails; it reads the value the driver reports, which can be its cached copy.

## Platform gaps

Windows does not detect a delivery shortfall yet, and `LostFrames` and `QueuedFrames` always return 0 there.
