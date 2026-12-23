// Package samplerate holds the sample rates both backends ask a device for.
package samplerate

// Standard lists the rates SupportedRates can report, in ascending order: the usual
// PCM rates and the ultrasonic ones used for bat audio. On Windows Open also asks for
// them, to tell a refused rate from a refused channel count and format.
var Standard = []int{
	8000, 11025, 16000, 22050, 32000, 44100, 48000,
	64000, 88200, 96000, 176400, 192000, 250000, 256000, 352800, 384000,
}
