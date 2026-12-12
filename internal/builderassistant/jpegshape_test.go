package builderassistant

import (
	"bytes"
	"encoding/base64"
	"image/color"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scannedJPEG is a JPEG of edge x edge pixels with the given frame marker
// (SOF0 baseline, SOF2 progressive) and components, filled up to size bytes
// with extra scans of almost no data. Each scan, were it decoded, would walk
// every 8x8 block of the image.
func scannedJPEG(sof byte, edge, components, size int) []byte {
	var b bytes.Buffer
	b.Write([]byte{0xFF, 0xD8})
	b.Write([]byte{0xFF, 0xDB, 0x00, 67, 0x00})
	for range 64 {
		b.WriteByte(1)
	}
	frame := []byte{0xFF, sof, 0x00, byte(8 + 3*components), 8,
		byte(edge >> 8), byte(edge), byte(edge >> 8), byte(edge), byte(components)}
	for c := range components {
		frame = append(frame, byte(c+1), 0x11, 0)
	}
	b.Write(frame)
	table := func(class byte, counts [16]byte, symbols []byte) {
		n := 2 + 1 + 16 + len(symbols)
		b.Write([]byte{0xFF, 0xC4, byte(n >> 8), byte(n), class << 4})
		b.Write(counts[:])
		b.Write(symbols)
	}
	table(0, [16]byte{1}, []byte{0x00})
	table(1, [16]byte{2}, []byte{0xE0, 0x00})
	blocks := ((edge + 7) / 8) * ((edge + 7) / 8)
	scan := []byte{0xFF, 0xDA, 0, byte(6 + 2*components), byte(components)}
	for c := range components {
		scan = append(scan, byte(c+1), 0x00)
	}
	scan = append(scan, 0, 0, 0)
	b.Write(scan)
	b.Write(make([]byte, (blocks*components+7)/8+4))
	data := []byte{0x7F, 0xFC, 0xFF, 0x00, 0xFB, 0x7F, 0xFC, 0xFF, 0x00, 0xFB}
	for b.Len()+10+len(data)+2 <= size {
		b.Write([]byte{0xFF, 0xDA, 0, 8, 1, 1, 0x00, 1, 63, 0})
		b.Write(data)
	}
	b.Write([]byte{0xFF, 0xD9})
	return b.Bytes()
}

// A JPEG is read only as a screenshot has it: baseline or extended
// sequential, never scanned more often than it has components. The shapes
// the decoder would spend its time on are refused from the file's segments,
// at the byte cap and the edge cap, before any of it is decoded.
func TestOnlyBaselineJPEGsOfFewScansAreRead(t *testing.T) {
	caps := referenceCaps{maxImages: 3, maxImageBytes: 3 << 20, maxEdge: 1540,
		jpegQuality: 85, maxHTMLBytes: 1 << 10, maxOutlineChars: 100}
	read := func(raw []byte) error {
		_, err := caps.image(jpegImage(raw))
		return err
	}

	// Progressive: the one frame the decoder reads that is not sequential.
	err := read(scannedJPEG(0xC2, 1540, 1, 3<<20))
	assert.Equal(t, refImageJPEGKind, refusedBy(t, err).reason)
	// The frames it does not read at all (lossless, arithmetic) are no
	// image of a format it knows.
	for _, sof := range []byte{0xC3, 0xC9, 0xCA} {
		err := read(scannedJPEG(sof, 1540, 1, 4<<10))
		assert.Equal(t, refImageFormat, refusedBy(t, err).reason, "SOF %#x", sof)
	}
	// Baseline with scans past its components.
	for _, components := range []int{1, 3} {
		err := read(scannedJPEG(0xC0, 1540, components, 3<<20))
		assert.Equal(t, refImageBroken, refusedBy(t, err).reason,
			"%d components", components)
	}
	// A real baseline file of the same size cap is read.
	ok := jpegBytes(t, solid(64, 64, color.RGBA{R: 90, A: 255}))
	require.NoError(t, read(ok))
}

func TestAJPEGWhoseSegmentsDoNotWalkIsRefused(t *testing.T) {
	ok := jpegBytes(t, solid(32, 32, color.White))
	for name, raw := range map[string][]byte{
		"no end of image":        ok[:len(ok)-2],
		"a segment past the end": append(append([]byte{}, ok[:20]...), 0xFF, 0xE1, 0xFF, 0xFF),
		"two frames":             insertAfterSOI(ok, ok[2:2+findSOS(ok)]),
	} {
		assert.Equal(t, refImageBroken, jpegShape(raw), name)
	}
	assert.Empty(t, jpegShape(ok))
}

// insertAfterSOI is raw with extra after its SOI.
func insertAfterSOI(raw, extra []byte) []byte {
	return append(append(append([]byte{}, raw[:2]...), extra...), raw[2:]...)
}

// findSOS is where raw's first scan starts.
func findSOS(raw []byte) int { return bytes.Index(raw[2:], []byte{0xFF, 0xDA}) }

// The cap on a preparation is on the whole request: three images at the
// byte cap, in one reference, are refused for the first that does not read.
func TestAReferenceOfUnreadableJPEGsIsRefusedAtTheFirst(t *testing.T) {
	bad := base64.StdEncoding.EncodeToString(scannedJPEG(0xC2, 64, 1, 4<<10))
	_, err := testCaps.prepare(&references{Images: []referenceImage{
		{MediaType: "image/jpeg", Data: bad}, {MediaType: "image/jpeg", Data: bad}}})
	assert.Equal(t, refImageJPEGKind, refusedBy(t, err).reason)
}
