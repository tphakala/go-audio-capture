package capture

// The rate queries have the same signature on every platform: this file has no build
// tag, so a changed one has to be changed here, and then no backend or stub can miss
// it.
var _, _ func(string, int, Format) (RateSupport, error) = SupportedRates, SupportedRatesVerified
