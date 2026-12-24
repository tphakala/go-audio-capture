//go:build windows && (amd64 || arm64)

package wasapi

import (
	"bytes"
	"errors"
	"slices"
	"testing"
)

// fakeCapture scripts the getPacketFn/releaseFn seam so fill()'s frame
// accounting is testable without audio hardware. It records every releaseFn
// argument so tests can assert IAudioCaptureClient::ReleaseBuffer is always
// called with the full packet frame count (even when frames are skipped).
type fakeCapture struct {
	pkts     []capturePacket
	hr       hresult // if set, getPacketFn returns it once the hrAt'th packet is reached
	hrAt     int
	i        int
	released []uint32
}

// fillClient builds a Client wired to the fake. channels/bits set blockAlign.
func fillClient(channels, bits int, pkts []capturePacket) (*Client, *fakeCapture) {
	fc := &fakeCapture{pkts: pkts}
	c := &Client{neg: Negotiated{Channels: channels, Bits: bits}}
	c.getPacketFn = func() (capturePacket, hresult) {
		if fc.hr != sOK && fc.i >= fc.hrAt {
			fc.i++
			return capturePacket{}, fc.hr
		}
		if fc.i >= len(fc.pkts) {
			return capturePacket{}, hrBufferEmpty
		}
		p := fc.pkts[fc.i]
		fc.i++
		return p, sOK
	}
	c.releaseFn = func(frames uint32) {
		clear(fc.pkts[fc.i-1].data) // the driver has its memory back
		fc.released = append(fc.released, frames)
	}
	return c, fc
}

// pcm16 makes a mono S16 buffer of `frames` frames all set to byte v.
func pcm16(frames int, v byte) []byte {
	b := make([]byte, frames*2)
	for i := range b {
		b[i] = v
	}
	return b
}

// pcm16seq makes a mono S16 buffer whose frame i is two bytes of value base+i, so
// a delivered region's exact offset is pinned (a wrong offset changes the bytes).
func pcm16seq(frames int, base byte) []byte {
	b := make([]byte, frames*2)
	for f := range frames {
		b[2*f] = base + byte(f)
		b[2*f+1] = base + byte(f)
	}
	return b
}

func TestFillDeliversWholePacket(t *testing.T) {
	c, fc := fillClient(1, 16, []capturePacket{{data: pcm16(4, 0xAA), frames: 4, devPos: 0}})
	buf := make([]byte, 4*2)
	n, lost, err := c.fill(buf)
	if err != nil || lost != 0 || n != 4 {
		t.Fatalf("fill = (%d, %d, %v), want (4, 0, nil)", n, lost, err)
	}
	if !bytes.Equal(buf, pcm16(4, 0xAA)) {
		t.Errorf("buf = %v, want 4 frames of 0xAA", buf)
	}
	if !slices.Equal(fc.released, []uint32{4}) {
		t.Errorf("releaseFn calls = %v, want [4]", fc.released)
	}
}

// TestFillSkipsOverlap is the ZxR bug: after a forward advance arms position
// tracking, a driver re-presents a buffer overlapping already-delivered frames
// (backward devicePosition). The overlapping prefix must be skipped, delivering
// only the new tail, and ReleaseBuffer must still get the FULL packet frames.
func TestFillSkipsOverlap(t *testing.T) {
	c, fc := fillClient(1, 16, []capturePacket{
		{data: pcm16seq(4, 0x10), frames: 4, devPos: 0}, // frames 0..4
		{data: pcm16seq(4, 0x20), frames: 4, devPos: 6}, // advance to arm posLive
		{data: pcm16seq(4, 0x40), frames: 4, devPos: 8}, // 8..12: overlaps by 2 (nextPos=10)
	})
	if n, _, _ := c.fill(make([]byte, 4*2)); n != 4 {
		t.Fatalf("first fill n = %d, want 4", n)
	}
	if n, _, _ := c.fill(make([]byte, 4*2)); n != 4 {
		t.Fatalf("second fill (advance) n = %d, want 4", n)
	}
	// Third: devPos 8 < nextPos 10, overlap of 2 frames skipped; deliver the last
	// 2 frames of 0x40 (bytes for frames 2 and 3: 0x42, 0x43), not the head.
	buf := make([]byte, 4*2)
	n, _, _ := c.fill(buf)
	if n != 2 {
		t.Fatalf("third fill n = %d, want 2 (2-frame overlap skipped)", n)
	}
	wantTail := pcm16seq(4, 0x40)[4:8] // frames 2,3 => 0x42,0x42,0x43,0x43
	if !bytes.Equal(buf[:4], wantTail) {
		t.Errorf("delivered = %v, want the non-overlapping tail %v", buf[:4], wantTail)
	}
	// ReleaseBuffer must get the full frame count of every packet, incl. the skip.
	if !slices.Equal(fc.released, []uint32{4, 4, 4}) {
		t.Errorf("releaseFn calls = %v, want [4 4 4] (full frames even on the skipped overlap)", fc.released)
	}
}

func TestFillWholePacketOverlapDeliversNothing(t *testing.T) {
	c, _ := fillClient(1, 16, []capturePacket{
		{data: pcm16(4, 0x11), frames: 4, devPos: 0}, // 0..4
		{data: pcm16(4, 0x22), frames: 4, devPos: 4}, // 4..8: advance, arms posLive
		{data: pcm16(4, 0x33), frames: 4, devPos: 0}, // fully re-presents 0..4
	})
	_, _, _ = c.fill(make([]byte, 4*2))
	_, _, _ = c.fill(make([]byte, 4*2))
	n, _, _ := c.fill(make([]byte, 4*2))
	if n != 0 {
		t.Errorf("re-presented packet delivered %d frames, want 0", n)
	}
}

// TestFillDevPosAlwaysZeroDeliversAll covers a driver that never advances
// devicePosition (constant 0): its packets must not be dropped as false overlaps, not
// even after one that is longer, as a late reader gets. Nor does its DATA_DISCONTINUITY
// flag count as a loss: usbaudio.sys sets it when nothing is missing.
func TestFillDevPosAlwaysZeroDeliversAll(t *testing.T) {
	c, _ := fillClient(1, 16, []capturePacket{
		{data: pcm16(3, 0x01), frames: 3, devPos: 0},
		{data: pcm16(6, 0x02), frames: 6, devPos: 0},
		{data: pcm16(3, 0x03), frames: 3, devPos: 0, flags: bufferFlagsDataDiscontinuity},
	})
	total := 0
	for range 3 {
		n, lost, err := c.fill(make([]byte, 6*2))
		if err != nil || lost != 0 {
			t.Fatalf("fill = (_, %d, %v), want no loss or error", lost, err)
		}
		total += n
	}
	if total != 12 {
		t.Errorf("constant-devPos stream delivered %d frames, want 12 (all)", total)
	}
}

// TestFillFragmentedRepresentationNoDuplicate: frames that were delivered already and
// are handed out again in pieces must not rewind the high-water mark, which would
// admit them a second time.
func TestFillFragmentedRepresentationNoDuplicate(t *testing.T) {
	c, _ := fillClient(1, 16, []capturePacket{
		{data: pcm16seq(4, 0x10), frames: 4, devPos: 0}, // 0..4
		{data: pcm16seq(4, 0x20), frames: 4, devPos: 4}, // 4..8: advance, arms posLive; nextPos=8
		{data: pcm16(2, 0x30), frames: 2, devPos: 0},    // re-present 0..2 (whole overlap)
		{data: pcm16(2, 0x40), frames: 2, devPos: 2},    // re-present 2..4 (whole overlap)
	})
	total := 0
	for range 4 {
		n, _, _ := c.fill(make([]byte, 4*2))
		total += n
	}
	if total != 8 {
		t.Errorf("delivered %d frames, want 8 (fragmented re-presentation must not duplicate)", total)
	}
}

func TestFillForwardGapIsLost(t *testing.T) {
	c, _ := fillClient(1, 16, []capturePacket{
		{data: pcm16(4, 0x11), frames: 4, devPos: 0},  // 0..4
		{data: pcm16(4, 0x22), frames: 4, devPos: 4},  // 4..8: advance, arms posLive
		{data: pcm16(4, 0x33), frames: 4, devPos: 20}, // jumps ahead: device dropped frames
	})
	_, _, _ = c.fill(make([]byte, 4*2))
	_, _, _ = c.fill(make([]byte, 4*2))
	n, lost, _ := c.fill(make([]byte, 4*2))
	if lost != 12 {
		t.Errorf("lost = %d, want the 12 frames the position jumped by", lost)
	}
	if n != 4 {
		t.Errorf("gap packet delivered %d frames, want 4 (new data still delivered)", n)
	}
}

// TestFillGetPacketError covers the getPacketFn error path (device-gone etc.).
func TestFillGetPacketError(t *testing.T) {
	c, fc := fillClient(1, 16, []capturePacket{{data: pcm16(4, 0x11), frames: 4, devPos: 0}})
	fc.hr, fc.hrAt = hrDeviceInvalidated, 0 // first getPacket returns the error
	_, _, err := c.fill(make([]byte, 4*2))
	if !errors.Is(err, ErrDeviceGone) {
		t.Errorf("fill err = %v, want ErrDeviceGone", err)
	}
}

// TestFillRestAndNextPacket reads packets of 4 and 5 frames in pieces of 3. The next packet
// goes behind the rest of the last one, also when audio is missing between the two: a caller
// that does one Read per tick would fall behind with less.
func TestFillRestAndNextPacket(t *testing.T) {
	c, fc := fillClient(1, 16, []capturePacket{
		{data: pcm16seq(4, 0x10), frames: 4, devPos: 0},
		{data: pcm16seq(4, 0x18), frames: 4, devPos: 4},
		{data: pcm16seq(5, 0x20), frames: 5, devPos: 13}, // 5 frames lost before it
	})
	fc.hr, fc.hrAt = hrDeviceInvalidated, 3
	got := make([]byte, 0, 13*2)
	for i, want := range []struct {
		n    int
		lost int64
	}{{3, 0}, {3, 0}, {3, 5}, {3, 0}, {1, 0}} {
		buf := make([]byte, 3*2+1) // the odd byte holds no frame
		n, lost, err := c.fill(buf)
		if n != want.n || lost != want.lost || err != nil {
			t.Errorf("fill %d = (%d, %d, %v), want (%d, %d, nil)", i, n, lost, err, want.n, want.lost)
		}
		got = append(got, buf[:n*2]...)
	}
	if want := slices.Concat(pcm16seq(4, 0x10), pcm16seq(4, 0x18), pcm16seq(5, 0x20)); !bytes.Equal(got, want) {
		t.Errorf("delivered %v, want %v", got, want)
	}
	if _, _, err := c.fill(make([]byte, 3*2)); !errors.Is(err, ErrDeviceGone) {
		t.Errorf("last fill = %v, want ErrDeviceGone", err)
	}
}

// TestFillKeepsTheRest has the rest of a packet and then a GetBuffer that yields nothing
// new, or silence. The rest must come unharmed.
func TestFillKeepsTheRest(t *testing.T) {
	rest, zeros := pcm16seq(4, 0x10)[3*2:], make([]byte, 2*2)
	for _, tt := range []struct {
		name string
		hr   hresult
		pkt  capturePacket
		want []byte
	}{
		{"BUFFER_EMPTY", hrBufferEmpty, capturePacket{}, rest},
		{"BUFFER_ERROR", hrBufferError, capturePacket{}, rest},
		{"failure", hrDeviceInvalidated, capturePacket{}, rest},
		{"no frames", sOK, capturePacket{devPos: 4}, rest},
		{"old frames only", sOK, capturePacket{data: pcm16(2, 9), frames: 2, devPos: 2}, rest},
		{"silence", sOK, capturePacket{data: pcm16(4, 9), frames: 4, devPos: 4, flags: bufferFlagsSilent}, slices.Concat(rest, zeros)},
	} {
		c, fc := fillClient(1, 16, []capturePacket{{data: pcm16seq(4, 0x10), frames: 4, devPos: 0}, tt.pkt})
		fc.hr, fc.hrAt = tt.hr, 1
		if n, _, err := c.fill(make([]byte, 3*2)); n != 3 || err != nil {
			t.Fatalf("%s: first fill = %d, %v, want 3 frames", tt.name, n, err)
		}
		buf := bytes.Repeat([]byte{0xee}, 3*2)
		n, lost, err := c.fill(buf)
		if !bytes.Equal(buf[:n*2], tt.want) || lost != 0 || err != nil {
			t.Errorf("%s behind the rest: fill = %v, %d lost, %v, want %v", tt.name, buf[:n*2], lost, err, tt.want)
		}
	}
}

// TestFillForgetsTheRest has a packet that fits behind the rest of the last one as a whole.
// Neither may come again.
func TestFillForgetsTheRest(t *testing.T) {
	c, _ := fillClient(1, 16, []capturePacket{
		{data: pcm16seq(4, 0x10), frames: 4, devPos: 0}, {data: pcm16seq(2, 0x14), frames: 2, devPos: 4},
	})
	all := pcm16seq(6, 0x10)
	for i, want := range [][]byte{all[:3*2], all[3*2:], {}} {
		buf := make([]byte, 3*2)
		if n, _, err := c.fill(buf); !bytes.Equal(buf[:n*2], want) || err != nil {
			t.Errorf("fill %d = %v, %v, want %v", i, buf[:n*2], err, want)
		}
	}
}

// TestFillIgnoresTheDiscontinuityFlag has a driver that sets the flag on every packet.
func TestFillIgnoresTheDiscontinuityFlag(t *testing.T) {
	const flag = bufferFlagsDataDiscontinuity
	c, _ := fillClient(1, 16, []capturePacket{
		{frames: 4, devPos: 0, flags: flag}, {frames: 4, devPos: 4, flags: flag}, {frames: 4, devPos: 8, flags: flag},
	})
	for i := range 3 {
		if n, lost, err := c.fill(make([]byte, 4*2)); n != 4 || lost != 0 || err != nil {
			t.Errorf("packet %d: fill = (%d, %d, %v), want (4, 0, nil)", i, n, lost, err)
		}
	}
}

// TestFillZeroFrameNonEmpty covers a packet of zero frames: nothing
// delivered, ReleaseBuffer(0) still called, no loss.
func TestFillZeroFrameNonEmpty(t *testing.T) {
	c, fc := fillClient(1, 16, []capturePacket{{frames: 0, devPos: 0}})
	n, lost, err := c.fill(make([]byte, 4*2))
	if n != 0 || lost != 0 || err != nil {
		t.Errorf("fill = (%d, %d, %v), want (0, 0, nil)", n, lost, err)
	}
	if !slices.Equal(fc.released, []uint32{0}) {
		t.Errorf("releaseFn calls = %v, want [0] (zero-frame packet still released)", fc.released)
	}
}

func TestFillCarriesOverflow(t *testing.T) {
	data := append(pcm16(2, 0x33), pcm16(2, 0x44)...) // 4 frames: 2x0x33 then 2x0x44
	c, _ := fillClient(1, 16, []capturePacket{{data: data, frames: 4, devPos: 0}})

	buf := make([]byte, 2*2) // room for only 2 frames
	n, _, _ := c.fill(buf)
	if n != 2 || !bytes.Equal(buf, pcm16(2, 0x33)) {
		t.Fatalf("first fill = %d frames %v, want 2 frames of 0x33", n, buf)
	}
	buf2 := make([]byte, 2*2)
	n, _, _ = c.fill(buf2)
	if n != 2 || !bytes.Equal(buf2, pcm16(2, 0x44)) {
		t.Fatalf("carry fill = %d frames %v, want 2 frames of 0x44", n, buf2)
	}
}

// TestFillCarrySpansManyReads drains one packet across several under-sized reads. It must
// come back whole and in order.
func TestFillCarrySpansManyReads(t *testing.T) {
	c, _ := fillClient(1, 16, []capturePacket{{data: pcm16seq(6, 0x10), frames: 6, devPos: 0}})
	got := make([]byte, 0, 6*2)
	for i := range 3 {
		buf := make([]byte, 2*2)
		n, _, err := c.fill(buf)
		if err != nil {
			t.Fatalf("read %d: %v", i, err)
		}
		if n != 2 {
			t.Fatalf("read %d delivered %d frames, want 2", i, n)
		}
		got = append(got, buf...)
	}
	if want := pcm16seq(6, 0x10); !bytes.Equal(got, want) {
		t.Errorf("reassembled %v, want the full 6-frame packet in order %v", got, want)
	}
}

func TestFillSilentDeliversZeros(t *testing.T) {
	c, _ := fillClient(1, 16, []capturePacket{{data: nil, frames: 4, devPos: 0, flags: bufferFlagsSilent}})
	buf := bytes.Repeat([]byte{0xFF}, 4*2)
	n, _, _ := c.fill(buf)
	if n != 4 {
		t.Fatalf("silent fill n = %d, want 4", n)
	}
	if !bytes.Equal(buf, make([]byte, 4*2)) {
		t.Errorf("silent packet should deliver zeros, got %v", buf)
	}
}

// TestFillSilentOverflowCarriesZeros covers the SILENT overflow-to-carry branch:
// a silent packet larger than buf carries a zeroed remainder.
func TestFillSilentOverflowCarriesZeros(t *testing.T) {
	c, _ := fillClient(1, 16, []capturePacket{
		{data: pcm16(4, 0x55), frames: 4, devPos: 0}, // its rest leaves audio in carryBuf
		{data: nil, frames: 4, devPos: 4, flags: bufferFlagsSilent},
	})
	for i, want := range []byte{0x55, 0x55, 0, 0} {
		buf := bytes.Repeat([]byte{0xFF}, 2*2) // room for 2 of the 4 frames
		if n, _, err := c.fill(buf); n != 2 || err != nil || !bytes.Equal(buf, pcm16(2, want)) {
			t.Fatalf("fill %d = %d frames %v, %v, want 2 of %#x", i, n, buf, err, want)
		}
	}
}

func TestFillEmptyPacket(t *testing.T) {
	c, _ := fillClient(1, 16, nil)
	n, lost, err := c.fill(make([]byte, 4*2))
	if n != 0 || lost != 0 || err != nil {
		t.Errorf("empty fill = (%d, %d, %v), want (0, 0, nil)", n, lost, err)
	}
}

// TestFillContiguousMatchesDeviceAdvance is the real-time invariant: across a
// contiguous packet stream, total delivered frames equal the device's advance.
func TestFillContiguousMatchesDeviceAdvance(t *testing.T) {
	pkts := make([]capturePacket, 0, 10)
	for i := range 10 {
		pkts = append(pkts, capturePacket{data: pcm16(4, byte(i)), frames: 4, devPos: uint64(i * 4)})
	}
	c, _ := fillClient(1, 16, pkts)
	total := 0
	for range pkts {
		n, _, err := c.fill(make([]byte, 4*2))
		if err != nil {
			t.Fatalf("fill: %v", err)
		}
		total += n
	}
	if total != 40 {
		t.Errorf("delivered %d frames over a contiguous 40-frame stream, want 40", total)
	}
}
