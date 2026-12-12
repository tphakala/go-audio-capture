# Device ids

`DeviceInfo.ID` is the field to persist, as long as `DeviceInfo.IDStable` is true. On Linux `DeviceInfo.HWAddr` is the current-boot `hw:card,device` for display, logs and `arecord`; it is not stable and must not be persisted.

On Windows both hold the opaque WASAPI endpoint id, which is stable, and `Card`, `Device`, `CardID`, `PortID` and `USB` stay at their zero values. `OpenDevice` there is equivalent to `Open` with `Config.Device` set to `DeviceInfo.ID`. The rest of this page is about Linux unless it says otherwise.

## Why not `hw:1,0`

ALSA card indices follow kernel probe order, so `hw:1,0` can name a different microphone after a reboot or a replug: plug two USB mics in and they can trade indices, and an application that stored `hw:1,0` then opens the wrong one. On Linux the id is therefore derived from sysfs and survives that, in one of three forms:

| Card | Id | Example |
|---|---|---|
| USB with a serial | `usb:<vid>:<pid>:s=<serial>:if=<n>,<dev>` | `usb:16d0:06f3:s=0384_2474750763FA81C9:if=0,0` |
| USB without a serial | `usb:<vid>:<pid>:p=<controller>-<devpath>:if=<n>,<dev>` | `usb:1686:067f:p=0000:00:14.0-3:if=0,0` |
| Non-USB | `hw:CARD=<card id>,DEV=<dev>` (alsa-lib syntax, see the caveat below) | `hw:CARD=Loopback,DEV=1` |

A device with a serial is keyed on the serial, so it keeps its id when moved to another port. One without a serial is keyed on the physical port instead, which keeps two identical units apart; `vid:pid` stays in the port form so a different model moved onto that port reports not-found rather than being opened as if it were the expected device. Bytes outside `[A-Za-z0-9._-]` are percent-escaped in both the serial and the port value, with the port keeping `:` raw so a PCI controller address stays readable. The USB bus number is deliberately unused, because bus numbers follow controller probe order.

The `hw:CARD=` form is only as unique as the kernel card id it carries. The kernel disambiguates two identical non-USB cards by suffixing the second (`PCH` and `PCH_1`) in probe order, so for duplicate non-USB cards this form inherits the same probe-order instability the USB forms are built to avoid; a bus-address-based non-USB id is tracked as future work.

The id falls back to `hw:N,D` with `IDStable` false whenever no stable form can be built: sysfs cannot be read (a container with a partial `/sys`), or a USB card reports no serial and no derivable port, or a non-USB card has no kernel card id. A false `IDStable` is the signal not to persist it.

## Opening and resolving

`Config.Device` accepts any of these, and still accepts a plain `hw:card,device` for interactive use. A stable id is resolved on every `Open`, `SupportedRates`, and `SupportedRatesVerified` call, never cached, and re-checked once more after the device is open, so a card swapped in the window between resolving and opening is caught rather than recorded. `OpenDevice` skips the search for a `DeviceInfo` you already hold (except a USB serial-form `ID` with no `PortID`, see below), but not the check after the open. `Resolve` answers the same question without opening anything:

```go
var amb *capture.AmbiguousDeviceError
d, err := capture.Resolve(persistedID)
switch {
case errors.As(err, &amb): // *AmbiguousDeviceError
    // Two units report the same serial. Pin one with a listed id; the library
    // will not guess, because opening a coin-flip device is the failure a
    // stable id exists to prevent.
case errors.Is(err, capture.ErrDeviceGone):
    // *DeviceNotFoundError: the hardware is not attached right now.
case err == nil:
    log.Printf("%s is currently %s", d.Name, d.HWAddr)
}
```

To open what `Resolve` returned without enumerating again (with one exception, below), pass it to `OpenDevice`. On Linux it opens `d.Card` and `d.Device` directly and then re-reads the card's identity from sysfs (`ID`, and `PortID` when set), so a `DeviceInfo` that went stale fails with `ErrDeviceGone` instead of opening another unit; resolve again and retry. `Config.Device` is ignored, and `Negotiated().Device` reports `d.ID`. A `DeviceInfo` with `IDStable` false opens its `hw:N,D` address unverified, as `Open` does. A USB `ID` in the serial form with no `PortID` is resolved as `Open` would, because nothing read after the open can tell two units with one serial apart. Persist the `ID`, not the `DeviceInfo`: its `Card` is a current-boot index.

```go
d, err := capture.Resolve(persistedID)
if err != nil {
    return err
}
s, err := capture.OpenDevice(d, capture.Config{Rate: 48000, Channels: 1, Format: capture.FormatS16LE})
if errors.Is(err, capture.ErrDeviceGone) {
    // The device moved or went away between Resolve and OpenDevice: Resolve again.
}
```

## Upgrading from v0.5.x

`DeviceInfo.ID` changed meaning on Linux in v0.6.0. In v0.5.x it was the current-boot `hw:card,device` address; it is now the sysfs-derived stable id described above. This is a behaviour change with no signature change, so `go get -u` picks it up silently across the v0 minor. Three things to check:

- A value your application persisted under v0.5.x is a `hw:card,device` string. It still opens, because `Config.Device` accepts the current-boot form for interactive use. But it no longer equals any `Devices()[i].ID`, so code that recognises a saved device by scanning for `ID == saved` stops matching. Compare the saved value against `DeviceInfo.HWAddr` instead, or pass it to `Resolve` to find the device and read its new stable `ID` to persist going forward.
- The new `ID` for a USB card is not valid `arecord` syntax (`arecord -D usb:16d0:...` does not parse). For an external tool that wants an ALSA device string, use `DeviceInfo.HWAddr` (the `hw:card,device` form), not `ID`.
- Unkeyed `DeviceInfo{...}` composite literals no longer compile, because the struct gained fields (`HWAddr`, `IDStable`, `PortID`, `CardID`, `USB`). Switch to keyed fields (`DeviceInfo{ID: ..., Name: ...}`), which is the form that survives a struct gaining fields.
