# Hardware gain controls (Linux)

`OpenControls` opens a card's ALSA control device (`/dev/snd/controlC<N>`) so a service can read and set mixer elements such as capture gain without `amixer` or libasound. It is separate from `Open` on purpose: opening a stream never reads or changes a control, and the library never applies a gain on its own.

```go
d, err := capture.Resolve("usb:16d0:06f3:s=0384_2474750763FA81C9:if=0,0")
if err != nil {
    return err
}
c, err := capture.OpenControls(d)
if err != nil {
    return err // ErrDeviceGone if a stable id's card is not the unit d names
}
defer c.Close()

raw, err := c.SetCaptureVolumePercent(60) // linear in raw steps, returns that raw value
switch {
case errors.Is(err, capture.ErrControlNotFound):
    // The device has no capture volume (the AudioMoth, for one): leave the gain alone.
case errors.As(err, new(*capture.AmbiguousControlError)):
    // Several capture volumes: pick one from List and use Set with its ControlID.
case err != nil:
    return err
}
info, _ := c.CaptureVolume() // range and dB scale; c.Get(info.ID) reads the value the driver reports
if db, ok := info.ValueDB(raw); ok {
    log.Printf("%s = %d (%.1f dB)", info.ID, raw, db)
}
```

## Reading and writing controls

`List`, `Info`, `Get` and `Set` work on BOOLEAN, INTEGER and ENUMERATED elements; BYTES, IEC958 and INTEGER64 elements are listed but cannot be read or written (`*ControlValueError`). `Set` takes one raw value per `Count` and checks type, access, count, range and the kernel's step rule before it writes, because the kernel validates driver elements only when built with `CONFIG_SND_CTL_INPUT_VALIDATION`; a refused value is a `*ControlValueError` and nothing is written. The kernel's step rule tests the value itself, not its distance from `Min`, so with a `Step` above 1 and a negative `Min` the accepted values are not what one might expect. dB information (`HasDB`, `MinDB`, `MaxDB`, `ValueDB`) comes from the element's TLV and is read-only: there is no dB setter.

## Capture volume

`CaptureVolume` selects the one active, readable and writable INTEGER mixer element named `Capture Volume` or ending in ` Capture Volume`. No match is `*ControlNotFoundError` (which matches `ErrControlNotFound`); several is `*AmbiguousControlError` listing them. It never prefers one over another. `SetCaptureVolumePercent` maps the percentage linearly onto the raw range (`amixer set N%` does the same, in raw steps, not dB), rounds half away from zero, and moves to the nearest value the step rule accepts.

## Persisting controls

Persist a `ControlID` (interface, device, subdevice, name, index), not its `NumID`: numeric ids are assigned in creation order and can name a different element after a driver reload or replug. Settings are not sticky: another mixer, PipeWire or `alsactl restore` can change the gain afterwards, and there is no read-back after `Set` (a driver that quantizes on write leaves a different value without an error, so call `Get`). `Set` and `SetCaptureVolumePercent` can also return nil on a USB card although some or all values were not written, for example while it is being unplugged ([details](errors.md#unplug-during-a-call-linux)). A `Controls` handle opened from a stable id is bound to the card it verified: after an unplug it returns `ErrDeviceGone` even if another unit takes the card number. A numeric `hw:N,D` id is not verified, as with `OpenDevice`, and a control node that is missing on a present card is returned as the open error. Every other platform returns `ErrCapabilitiesUnsupported`. `gac-rec -controls`, `-set` and `-capture-volume` drive the same calls from the command line.
