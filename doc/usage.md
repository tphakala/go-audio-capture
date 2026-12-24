# Usage

The API is the same on Linux and Windows; only the device string differs (see [Device ids](device-ids.md)). The full reference is on [pkg.go.dev](https://pkg.go.dev/github.com/tphakala/go-audio-capture).

## Capturing

```go
devs, err := capture.Devices()
if err != nil {
    log.Fatal(err)
}
if len(devs) == 0 {
    log.Fatal("no capture devices found")
}
// devs[0].ID: "usb:16d0:06f3:s=0384_2474750763FA81C9:if=0,0", HWAddr: "hw:2,0", ...

s, err := capture.Open(capture.Config{
    Device:   devs[0].ID, // persist this, not the hw: address
    Rate:     256000,     // exact; a rate the device cannot do fails, never silently substitutes
    Channels: 1,
    Format:   capture.FormatS16LE,
})
if err != nil {
    log.Fatal(err)
}
defer s.Close()

if err := s.Start(); err != nil {
    log.Fatal(err)
}
buf := make([]byte, s.Negotiated().PeriodFrames*2) // 1 ch * 2 bytes
for {
    frames, err := s.Read(buf) // blocks a period; recovers xruns internally
    if errors.Is(err, capture.ErrClosed) {
        break
    }
    if err != nil {
        log.Fatal(err)
    }
    _ = frames // buf[:frames*2] is fresh S16LE PCM
}
```

`Read` is blocking and single-consumer. `Close` may be called from another goroutine to unblock it. Overruns are recovered internally and counted in `Stream.Xruns()`; [Failure handling](errors.md) lists every error and what to do about it.

`Stream.Negotiated` reports what the hardware agreed to: a `Config` with the actual values, and `ValidBits`, the number of bits per sample the driver accepted as audio. On Windows `FormatS32LE` is tried with 32, then 24, then 20 of them; on Linux `ValidBits` is always 0 (not known).

### Lost frames

`Read` returns the next audio after an overrun, so frames counted from its results alone fall behind the clock. `Stream.LostFrames()` is the running total of the frames that are missing: lost to overruns, on Linux also to system suspends and restarted stalls, and on Windows also those the device did not send. It is updated before the `Read` that reports the loss returns, so adding it keeps a position on the capture clock:

```go
// var delivered int64, declared before the read loop
frames, err := s.Read(buf)
if err != nil {
    log.Fatal(err)
}
pos := delivered + int64(s.LostFrames()) // frames from Start (on Windows from the first Read) to buf[0]
delivered += int64(frames)
```

On Linux the number is an estimate, not a sample count ([how exact it is](errors.md#recovery-inside-read-linux)). On Windows a loss that the driver shows is exact or right to a few ms. One that only the clock shows is an estimate, 10 to 20 ms too long in the measurements, and is added some packets late, so `pos` is behind until then ([which losses](platforms.md#lost-and-queued-frames)). What was lost before the first `Read` returned is not counted there.

### Capture time

`Read` returns audio that was captured some time before it returns, more so when the caller fell behind. `Stream.QueuedFrames()` estimates how many captured frames the last successful `Read` left in the buffer, so the first frame it returned was captured `frames + QueuedFrames()` frames before `Read` returned. Note the time right after `Read` returns to date what it read:

```go
rate := s.Negotiated().Rate // before the read loop
frames, err := s.Read(buf)
returned := time.Now()
if err != nil {
    log.Fatal(err)
}
back := time.Duration(float64(frames+s.QueuedFrames()) / float64(rate) * float64(time.Second))
captured := returned.Add(-back) // when buf[0] was captured; pos from the example above is its position
```

It stays close to 0 while the caller keeps up, on Windows within about two periods, and counts a backlog down as the caller drains it.

On Linux the kernel reports the buffer level only to a query that can itself stop a full stream, so the estimate comes from the times `Read` returns, measured by the kernel at the first `Read`, after each recovery, and about once a second (every 10 periods when that is longer). It can be off by a period, the step in which some drivers report their position, and by the best wake-up latency. A pause longer than the buffer reads as the buffer. When the device stops delivering without an error yet, that time reads as queued until the stream recovers or until the next measurement after delivery goes on. Time the system spends suspended is not counted, so the frames of a `Read` that a suspend interrupted, and on a device that resumes in place the audio still in the buffer, were captured before the suspend and their dates come out late by the length of the suspend. The time from the microphone to the buffer is not included, nor the caller's own delay before it notes the time.

On Windows the estimate also comes from the times packets arrive, with [other limits](platforms.md#lost-and-queued-frames). It includes audio that was lost behind what `Read` returned, so it can be more than the buffer. When a gap lies inside what `Read` returned, `pos` and `captured` are right on one side of the gap only.

## Period and buffer size

The driver's buffer goes on filling while your reader is held up, for example by an analysis that uses every CPU. When it is full, audio is lost. By default `Open` therefore asks for a buffer of 2 s, or as much as the device takes. A long buffer costs memory in the driver and does not delay the audio. A long `Read` does on Linux, where it returns once the slice is full: one period (`Negotiated().PeriodFrames`) at a time keeps the delay short. On Windows it returns with each packet, mostly one period.

`Config.PeriodFrames` defaults to a 20 ms period on Linux and to the endpoint's own on Windows, mostly 10 ms. `Config.Periods` is the fewest periods the buffer may have. All of these are targets: a period below 1 ms (on Windows, below the endpoint's minimum), fewer than 2 periods, or a buffer below 20 ms is raised, the device may adjust the result to the nearest values it accepts, and `Negotiated` reports what it granted.

Not every device takes 2 s:

- HD Audio on Linux takes at most 32 periods, 640 ms at the default period. Set a longer `PeriodFrames` for more.
- The Windows driver for USB Audio 1.0 takes fewer than 64 periods, so `Open` asks it for fewer and longer ones, 50 of 40 ms for 2 s. With `PeriodFrames` set the buffer is 63 of those at most.
- Old kernels and some Linux drivers limit the buffer in bytes, which matters at high rates and channel counts.
- When a driver refuses the buffer, mostly because it cannot allocate it, `Open` halves it until it fits, on Linux down to `Periods` (4 when that is 0).

Set `Config.BufferFrames` to ask for another length: 540 ms at 48 kHz is `BufferFrames: 25920`, and a device that grants 20 ms periods then gets 27 of them. That is a target too: when the device takes no more, `Open` succeeds with less, and `Negotiated().BufferFrames` is what was granted. On Windows `Open` asks for 2 s at most.

`Open` with the `Config` of a `Negotiated` gives the same geometry again, except that a buffer under 20 ms, or a single period, is raised when the device can do more. Its `BufferFrames` is a minimum like any other, so set it to 0 when reopening with a smaller `PeriodFrames` or `Periods`. All three are counts, not durations: at another `Rate` set them again, or to 0 for the defaults.

## Sample formats

| Format | Layout | Bytes per sample | Platforms |
|---|---|---|---|
| `FormatS16LE` | signed 16-bit integer | 2 | Linux, Windows |
| `FormatS32LE` | signed 32-bit integer | 4 | Linux, Windows |
| `FormatF32LE` | 32-bit IEEE-754 float | 4 | Linux, Windows |
| `FormatS243LE` | 24-bit integer packed in 3 bytes (ALSA `S24_3LE`) | 3 | Linux, Windows |
| `FormatS24LE` | 24 valid bits in the low 3 bytes of a 4-byte word (ALSA `S24_LE`) | 4 | Linux |

All are little-endian. The requested format is negotiated with the hardware exactly or `Open` fails, and `Read` returns the raw samples. A consumer that needs another width converts them itself.

- Float is accepted only when the hardware itself offers it, which many devices do not.
- Many USB Audio Class microphones expose only `FormatS243LE`. Some PCI interfaces deliver `FormatS24LE`; its padding byte is passed through as the device wrote it.
- WASAPI has no layout with 24 bits in the low bytes, so the Windows backend rejects `FormatS24LE` with a `*ConfigError`. Open an endpoint that takes only 24 bits in a 32-bit container as `FormatS32LE`: the 24 bits are the high ones, `Negotiated().ValidBits` is 24, and the low byte is passed through as delivered.

## Supported rates

`SupportedRates` lists the rates a device accepts for a channel count and format, for example to offer the user a menu:

```go
rs, err := capture.SupportedRates(devs[0].ID, 1, capture.FormatS16LE)
// rs.Rates == []int{192000, 256000, 384000}       // discrete, ascending
// rs.Min, rs.Max == 192000, 384000
```

On Linux it opens the device once, non-blocking, and issues only `HW_REFINE` ioctls, one per candidate rate. It never runs `HW_PARAMS`, `PREPARE` or `START`, so it does not change the device state or disturb a stream another process holds.

On Linux `Min` and `Max` are the raw `HW_REFINE` window, so a rate between them can work although it is not listed. `Rates` is empty, with a nil error, when none of the standard rates works. Some USB devices advertise a continuous rate window but commit only one rate, so there `SupportedRatesVerified` runs the same query and then commits each advertised rate with `HW_PARAMS` at the default period size, dropping the ones the device refuses. It costs one commit per rate, so use it for occasional discovery.

On Windows both are the same query: it asks the driver with `IsFormatSupported` and initializes nothing, so it does not disturb a capture in another process. `Min` and `Max` are the lowest and highest listed rate. A list does not prove that `Open` succeeds: the query notices neither an endpoint in use nor the microphone privacy setting.

Both return:

- on Linux, `ErrDeviceInUse` when another process holds the device (`ErrDeviceGone` if the busy card is no longer the unit a stable id resolved to);
- `*BadFormatError` when the hardware cannot do the channel and format combination at any rate (on Windows, at any standard rate and the rate of its default format: `Open` can still work at another one). On Linux `MinChannels` and `MaxChannels` carry the accepted range as bounds only: a device taking 1, 2 or 8 channels reports 1..8;
- `*ConfigError` for a channel count out of range, and on Windows for `FormatS24LE`;
- `*BadDeviceError` for a malformed id and, on Windows, for the id of a playback endpoint (Windows checks only the beginning of an id, so one that was cut off is `ErrDeviceGone`);
- on Linux, `*AmbiguousDeviceError` when several units report the serial in the id;
- `ErrDeviceGone` when the device is missing or was removed during the query, or the Windows audio service is not running (on Linux, [unplug during a call](errors.md#unplug-during-a-call-linux) covers a removal still in progress);
- on Windows, `ErrExclusiveNotAllowed` when exclusive access is disabled for the endpoint;
- on Linux, an error that wraps `EACCES` when the process may not open the device node;
- on Windows, an error that matches no type or sentinel listed here and names `IsFormatSupported`, when the endpoint contradicts itself on being asked again at the end (it refuses a format it took, or takes its default format only after a refusal), because the list could be short;
- on Linux, from `SupportedRatesVerified` only, the driver's `ENOMEM` unchanged when the buffer for a rate cannot be allocated, which can be temporary;
- `ErrCapabilitiesUnsupported` on platforms other than Linux and Windows on amd64 or arm64.

[Failure handling](errors.md) says what to do about each. A static rate list helps when the device can work although the query has no answer: after `ErrDeviceInUse`, `ENOMEM` and `ErrCapabilitiesUnsupported`, and on Windows after an error that matches none of these types and sentinels.

## gac-rec

`cmd/gac-rec` is a small debug recorder used for hardware validation:

```sh
go run ./cmd/gac-rec -list
go run ./cmd/gac-rec -d 'usb:16d0:06f3:s=0384_2474750763FA81C9:if=0,0' -r 256000 -c 1 -f s16 -t 10s -o out.wav
go run ./cmd/gac-rec -d hw:1,0 -r 256000 -c 1 -f s16 -t 10s -o out.wav    # the unstable address still works
go run ./cmd/gac-rec -d hw:1,0 -r 48000 -c 2 -f s16 -p 1000 -n 3 -t 10s   # request a period geometry (-p frames, -n periods)
go run ./cmd/gac-rec -d hw:1,0 -r 48000 -c 2 -f s16 -p 2880 -b 25920 -t 10s  # at least 540 ms of buffer (-b frames)
go run ./cmd/gac-rec -d hw:1,0 -c 2 -f s16 -rates                         # SupportedRates and SupportedRatesVerified, with timing
go run ./cmd/gac-rec -d "default" -r 48000 -c 2 -f s16 -t 10s -o out.wav  # Windows: an endpoint id or "default"
```

`-controls`, `-set` and `-capture-volume` drive the [gain controls](controls.md) on Linux.
