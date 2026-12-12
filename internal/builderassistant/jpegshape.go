package builderassistant

import "bytes"

// A JPEG is read only in the shape a screenshot has: one baseline or
// extended sequential frame, each of its scans a pass over the image at most
// once per component. The decoder's cost is the image's blocks times its
// scans, and image/jpeg bounds neither the scans nor, once it is decoding,
// the time (image.Decode takes no context), so the file's marker segments
// are walked first, in time linear in its bytes, and a file of any other
// shape is refused before it is decoded.

// The JPEG markers the walk knows (ITU-T T.81, table B.1; the names are
// image/jpeg's).
const (
	jpegTEM  = 0x01
	jpegSOF0 = 0xC0 // baseline sequential
	jpegSOF1 = 0xC1 // extended sequential
	jpegDHT  = 0xC4
	jpegJPG  = 0xC8 // reserved: not a frame
	jpegDAC  = 0xCC
	jpegRST0 = 0xD0
	jpegRST7 = 0xD7
	jpegEOI  = 0xD9
	jpegSOS  = 0xDA
	jpegFill = 0xFF
	// sofFirst and sofLast bound the frame markers (SOF0 to SOF15), which
	// DHT, JPG and DAC sit among.
	sofFirst = 0xC0
	sofLast  = 0xCF
	// sofComponents is where a frame header holds its component count:
	// after its length (2 bytes, taken off the segment), the precision (1),
	// the height and the width (2 each).
	sofComponents = 5
)

func isFrameMarker(m byte) bool {
	return m >= sofFirst && m <= sofLast &&
		m != jpegDHT && m != jpegJPG && m != jpegDAC
}

// jpegShape answers the reason a JPEG (whose SOI the decoder has already
// read) is refused, "" when it has the shape of a screenshot: refImageJPEGKind
// for a frame other than baseline or extended sequential (progressive,
// lossless, arithmetic), refImageBroken for a file whose segments do not
// walk or that scans more often than it has components.
func jpegShape(raw []byte) string {
	pos := 2 // past SOI
	components, scans := 0, 0
	framed := false
	for pos < len(raw) {
		i := bytes.IndexByte(raw[pos:], jpegFill)
		if i < 0 {
			break
		}
		pos += i + 1
		for pos < len(raw) && raw[pos] == jpegFill {
			pos++ // fill bytes before a marker
		}
		if pos >= len(raw) {
			break
		}
		marker := raw[pos]
		pos++
		switch {
		case marker == 0x00, marker == jpegTEM,
			marker >= jpegRST0 && marker <= jpegRST7:
			continue // no length, no data
		case marker == jpegEOI:
			if !framed {
				return refImageBroken
			}
			return ""
		}
		if pos+2 > len(raw) {
			return refImageBroken
		}
		length := int(raw[pos])<<8 | int(raw[pos+1])
		if length < 2 || pos+length > len(raw) {
			return refImageBroken
		}
		segment := raw[pos+2 : pos+length]
		pos += length

		switch {
		case isFrameMarker(marker):
			if framed {
				return refImageBroken
			}
			if marker != jpegSOF0 && marker != jpegSOF1 {
				return refImageJPEGKind
			}
			if len(segment) <= sofComponents {
				return refImageBroken
			}
			framed = true
			components = int(segment[sofComponents])
		case marker == jpegSOS:
			scans++
			if !framed || scans > components {
				return refImageBroken
			}
			pos = skipEntropyData(raw, pos)
		}
	}
	return refImageBroken // no EOI
}

// skipEntropyData answers where the entropy-coded data that starts at pos
// ends: at the next marker that is not a stuffed 0xFF 0x00, a restart or a
// fill byte.
func skipEntropyData(raw []byte, pos int) int {
	for pos < len(raw) {
		i := bytes.IndexByte(raw[pos:], jpegFill)
		if i < 0 {
			return len(raw)
		}
		pos += i
		if pos+1 >= len(raw) {
			return len(raw)
		}
		switch next := raw[pos+1]; {
		case next == 0x00, next >= jpegRST0 && next <= jpegRST7:
			pos += 2
		case next == jpegFill:
			pos++
		default:
			return pos
		}
	}
	return len(raw)
}
