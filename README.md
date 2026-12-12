# go-audio-capture

[![CI](https://github.com/tphakala/go-audio-capture/actions/workflows/ci.yml/badge.svg)](https://github.com/tphakala/go-audio-capture/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/tphakala/go-audio-capture.svg)](https://pkg.go.dev/github.com/tphakala/go-audio-capture)
[![codecov](https://codecov.io/gh/tphakala/go-audio-capture/branch/main/graph/badge.svg)](https://codecov.io/gh/tphakala/go-audio-capture)
[![Go Version](https://img.shields.io/github/go-mod/go-version/tphakala/go-audio-capture)](go.mod)
[![Latest tag](https://img.shields.io/github/v/tag/tphakala/go-audio-capture?sort=semver&label=release)](https://github.com/tphakala/go-audio-capture/tags)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/tphakala/go-audio-capture/badge)](https://scorecard.dev/viewer/?uri=github.com/tphakala/go-audio-capture)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
[![Sponsor](https://img.shields.io/github/sponsors/tphakala?logo=githubsponsors&color=ea4aaa&label=Sponsor)](https://github.com/sponsors/tphakala)

Pure Go, cgo-free audio capture for Linux and Windows. macOS is planned.

General-purpose audio libraries reach the hardware through userspace layers and cgo, and both get in the way of capture work: ALSA's `dsnoop` silently resamples a 256 kHz capture down to 48 kHz content, errors surface as an opaque "Invalid argument", and device ids change with probe order. go-audio-capture talks to the kernel (ALSA) and to WASAPI directly, so you get exactly what the hardware captures, or an error that says why not.

- **No cgo.** Builds with `CGO_ENABLED=0` into a static binary. No libasound, no C toolchain, and cross-compiling for a Raspberry Pi is a plain `go build`.
- **No silent conversion.** Rate, channel count and sample format are negotiated with the device as requested, or `Open` fails with a typed error.
- **Made for unattended capture.** Overruns are recovered and counted, and on Linux so are system suspend and driver stalls. A busy, missing or unplugged device is a specific error, and `Close` always unblocks a waiting `Read`.
- **Stable device ids.** A saved device keeps meaning the same hardware after a reboot or replug.
- **Wide hardware range.** Used with everything from USB microphones to studio interfaces and the 384 kHz AudioMoth ultrasonic recorder.

It only captures: playback, resampling and format conversion belong in other libraries. The API may change before v1.0.0.

## Install

```sh
go get github.com/tphakala/go-audio-capture
```

## Example

```go
devs, err := capture.Devices()
if err != nil {
    log.Fatal(err)
}
if len(devs) == 0 {
    log.Fatal("no capture devices found")
}

s, err := capture.Open(capture.Config{
    Device:   devs[0].ID,
    Rate:     48000,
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
buf := make([]byte, s.Negotiated().PeriodFrames*2) // mono, 2 bytes per sample
for {
    frames, err := s.Read(buf) // blocks until audio arrives
    if err != nil {
        log.Fatal(err)
    }
    process(buf[:frames*2])
}
```

## Documentation

- [Usage](doc/usage.md): capturing, sample formats, supported rates, the `gac-rec` test recorder
- [Device ids](doc/device-ids.md): which id to save, and how to find the device again
- [Failure handling](doc/errors.md): every error and what to do about it
- [Gain controls](doc/controls.md): reading and setting capture volume on Linux
- [Platforms](doc/platforms.md): backends, architectures and tested hardware
- [Performance](doc/performance.md): CPU and memory compared with malgo/miniaudio
- [API reference](https://pkg.go.dev/github.com/tphakala/go-audio-capture) on pkg.go.dev

## Sponsor

go-audio-capture is maintained in my own time. If it is useful to you or your project, you can support continued maintenance through GitHub Sponsors; sponsorship is entirely optional and never gates any feature.

[![Sponsor on GitHub](https://img.shields.io/github/sponsors/tphakala?logo=githubsponsors&color=ea4aaa&label=Sponsor%20%40tphakala)](https://github.com/sponsors/tphakala)

## License

[MIT](LICENSE)
