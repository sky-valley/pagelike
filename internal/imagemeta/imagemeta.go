// Package imagemeta removes metadata (EXIF, XMP, IPTC, text chunks) from
// JPEG, PNG and WebP images without re-encoding them (pagelike extension,
// issue #3). Photos from phones carry the camera, the time and often the
// GPS position; participants rarely mean to publish them.
//
// Pixels are untouched. A JPEG's EXIF orientation survives as a minimal
// EXIF block holding only that tag, so phone photos keep displaying upright.
// ICC colour profiles are kept.
package imagemeta

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
)

// ErrMalformed reports an image whose container could not be walked while
// it holds something that looks like metadata, which therefore cannot be
// removed reliably.
var ErrMalformed = errors.New("imagemeta: malformed image")

// Format names the container Strip recognized from the bytes ("" if none).
func Format(b []byte) string {
	switch {
	case len(b) >= 3 && b[0] == 0xFF && b[1] == 0xD8 && b[2] == 0xFF:
		return "jpeg"
	case len(b) >= 8 && string(b[:8]) == "\x89PNG\r\n\x1a\n":
		return "png"
	case len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return "webp"
	}
	return ""
}

// Strip returns b without its metadata. Bytes that are not a JPEG, PNG or
// WebP image (by their signature, whatever the declared type) are returned
// unchanged. A recognized image that cannot be walked is returned unchanged
// when nothing in it looks like metadata (browsers render many damaged
// files), and is ErrMalformed otherwise. changed reports whether anything
// was removed.
func Strip(b []byte) (out []byte, changed bool, err error) {
	switch Format(b) {
	case "jpeg":
		out, changed, err = stripJPEG(b)
	case "png":
		out, changed, err = stripPNG(b)
	case "webp":
		out, changed, err = stripWebP(b)
	default:
		return b, false, nil
	}
	if errors.Is(err, ErrMalformed) && !looksLikeMetadata(b) {
		return b, false, nil
	}
	return out, changed, err
}

// metadataSignatures are byte strings every EXIF, XMP, IPTC or PNG text
// block carries.
var metadataSignatures = [][]byte{
	[]byte("Exif\x00"), []byte("http://ns.adobe.com/xap/"), []byte("x:xmpmeta"), []byte("8BIM"),
	[]byte("eXIf"), []byte("tEXt"), []byte("iTXt"), []byte("zTXt"), []byte("EXIF"), []byte("XMP "),
}

func looksLikeMetadata(b []byte) bool {
	for _, s := range metadataSignatures {
		if bytes.Contains(b, s) {
			return true
		}
	}
	return false
}

// JPEG: drop APP1 (EXIF, XMP) and APP13 (Photoshop/IPTC) before the first
// scan, keep everything else (APP0 JFIF, APP2 ICC, APP14 Adobe, tables);
// the entropy-coded data after SOS is copied as is.
func stripJPEG(b []byte) ([]byte, bool, error) {
	out := make([]byte, 0, len(b))
	out = append(out, 0xFF, 0xD8)
	changed := false
	orientation := 0
	i := 2
	for {
		if i >= len(b) || b[i] != 0xFF {
			return nil, false, ErrMalformed
		}
		for i < len(b) && b[i] == 0xFF { // fill bytes
			i++
		}
		if i >= len(b) {
			return nil, false, ErrMalformed
		}
		m := b[i]
		i++
		switch {
		case m == 0xD9: // EOI before any scan
			if !changed {
				return b, false, nil
			}
			return append(out, 0xFF, m), true, nil
		case m == 0x01 || (m >= 0xD0 && m <= 0xD7): // no length
			out = append(out, 0xFF, m)
			continue
		}
		if i+2 > len(b) {
			return nil, false, ErrMalformed
		}
		n := int(binary.BigEndian.Uint16(b[i:]))
		if n < 2 || i+n > len(b) {
			return nil, false, ErrMalformed
		}
		seg := b[i+2 : i+n]
		switch m {
		case 0xE1, 0xED:
			if m == 0xE1 && orientation == 0 {
				orientation = exifOrientation(seg)
				if orientation > 1 && bytes.Equal(b[i-2:i+n], minimalExif(orientation)) {
					// Already stripped: keep it where it is.
					out = append(out, b[i-2:i+n]...)
					orientation = -1
					break
				}
			}
			changed = true
		case 0xDA: // start of scan: the rest is image data
			if orientation > 1 {
				out = append(out, minimalExif(orientation)...)
			}
			if !changed {
				return b, false, nil
			}
			out = append(out, 0xFF, m)
			out = append(out, b[i:]...)
			return out, true, nil
		default:
			out = append(out, 0xFF, m)
			out = append(out, b[i:i+n]...)
		}
		i += n
	}
}

// exifOrientation reads tag 0x0112 from IFD0 of an APP1 Exif payload
// (0 when absent or unreadable).
func exifOrientation(seg []byte) int {
	if len(seg) < 14 || string(seg[:6]) != "Exif\x00\x00" {
		return 0
	}
	t := seg[6:]
	var bo binary.ByteOrder
	switch string(t[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return 0
	}
	if bo.Uint16(t[2:]) != 42 {
		return 0
	}
	off := int(bo.Uint32(t[4:]))
	if off < 8 || off+2 > len(t) {
		return 0
	}
	count := int(bo.Uint16(t[off:]))
	for k := 0; k < count; k++ {
		e := off + 2 + 12*k
		if e+12 > len(t) {
			return 0
		}
		if bo.Uint16(t[e:]) == 0x0112 && bo.Uint16(t[e+2:]) == 3 {
			if v := int(bo.Uint16(t[e+8:])); v >= 1 && v <= 8 {
				return v
			}
			return 0
		}
	}
	return 0
}

// minimalExif is an APP1 segment whose only tag is the orientation.
func minimalExif(orientation int) []byte {
	tiff := []byte{
		'M', 'M', 0, 42, 0, 0, 0, 8, // header, IFD0 at 8
		0, 1, // one entry
		0x01, 0x12, 0, 3, 0, 0, 0, 1, 0, byte(orientation), 0, 0, // Orientation, SHORT, 1
		0, 0, 0, 0, // no next IFD
	}
	payload := append([]byte("Exif\x00\x00"), tiff...)
	seg := []byte{0xFF, 0xE1, 0, 0}
	binary.BigEndian.PutUint16(seg[2:], uint16(len(payload)+2))
	return append(seg, payload...)
}

// PNG: drop the eXIf, tEXt, iTXt and zTXt chunks (and tIME); keep the
// rest, colour profiles included.
func stripPNG(b []byte) ([]byte, bool, error) {
	out := append(make([]byte, 0, len(b)), b[:8]...)
	changed := false
	i := 8
	for i < len(b) {
		if i+12 > len(b) {
			return nil, false, ErrMalformed
		}
		n := int(binary.BigEndian.Uint32(b[i:]))
		if n < 0 || n > len(b)-i-12 {
			return nil, false, ErrMalformed
		}
		typ := string(b[i+4 : i+8])
		end := i + 12 + n
		if crc32.ChecksumIEEE(b[i+4:i+8+n]) != binary.BigEndian.Uint32(b[i+8+n:]) {
			return nil, false, ErrMalformed
		}
		switch typ {
		case "eXIf", "tEXt", "iTXt", "zTXt", "tIME":
			changed = true
		default:
			out = append(out, b[i:end]...)
		}
		i = end
		if typ == "IEND" {
			if !changed {
				return b, false, nil
			}
			return append(out, b[i:]...), true, nil // trailing bytes, as stored
		}
	}
	return nil, false, ErrMalformed
}

// WebP: drop the EXIF and XMP chunks, clear their VP8X flags and fix the
// RIFF size.
func stripWebP(b []byte) ([]byte, bool, error) {
	size := int(binary.LittleEndian.Uint32(b[4:]))
	if size < 4 || size+8 > len(b) {
		return nil, false, ErrMalformed
	}
	body := b[12 : 8+size]
	var out bytes.Buffer
	changed := false
	for i := 0; i < len(body); {
		if i+8 > len(body) {
			return nil, false, ErrMalformed
		}
		typ := string(body[i : i+4])
		n := int(binary.LittleEndian.Uint32(body[i+4:]))
		end := i + 8 + n + n%2
		if n < 0 || i+8+n > len(body) {
			return nil, false, ErrMalformed
		}
		if end > len(body) {
			end = len(body)
		}
		switch typ {
		case "EXIF", "XMP ":
			changed = true
		case "VP8X":
			c := append([]byte(nil), body[i:end]...)
			if n >= 1 {
				c[8] &^= 0x08 | 0x04 // EXIF and XMP present
			}
			out.Write(c)
		default:
			out.Write(body[i:end])
		}
		i = end
	}
	if !changed {
		return b, false, nil
	}
	res := make([]byte, 12, 12+out.Len())
	copy(res, b[:12])
	binary.LittleEndian.PutUint32(res[4:], uint32(4+out.Len()))
	return append(res, out.Bytes()...), true, nil
}
