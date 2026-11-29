package imagemeta

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"testing"
)

func picture() image.Image {
	img := image.NewRGBA(image.Rect(0, 0, 8, 6))
	for y := 0; y < 6; y++ {
		for x := 0; x < 8; x++ {
			img.Set(x, y, color.RGBA{uint8(30 * x), uint8(40 * y), 120, 255})
		}
	}
	return img
}

// exifAPP1 is an APP1 Exif segment with an orientation and a GPS IFD
// pointer and the camera make, little-endian.
func exifAPP1(orientation uint16) []byte {
	var t bytes.Buffer
	t.WriteString("II")
	binary.Write(&t, binary.LittleEndian, uint16(42))
	binary.Write(&t, binary.LittleEndian, uint32(8))
	entries := [][3]uint32{{0x010F, 2, 0}, {0x0112, 3, uint32(orientation)}, {0x8825, 4, 0}}
	binary.Write(&t, binary.LittleEndian, uint16(len(entries)))
	data := 8 + 2 + 12*len(entries) + 4
	for _, e := range entries {
		binary.Write(&t, binary.LittleEndian, uint16(e[0]))
		binary.Write(&t, binary.LittleEndian, uint16(e[1]))
		switch e[0] {
		case 0x010F:
			binary.Write(&t, binary.LittleEndian, uint32(12))
			binary.Write(&t, binary.LittleEndian, uint32(data))
		case 0x0112:
			binary.Write(&t, binary.LittleEndian, uint32(1))
			binary.Write(&t, binary.LittleEndian, uint16(e[2]))
			binary.Write(&t, binary.LittleEndian, uint16(0))
		default:
			binary.Write(&t, binary.LittleEndian, uint32(1))
			binary.Write(&t, binary.LittleEndian, uint32(data+12))
		}
	}
	binary.Write(&t, binary.LittleEndian, uint32(0))
	t.WriteString("SecretPhone\x00")
	t.WriteString("GPSLatitude=51.5007N GPSLongitude=0.1246W")
	return segment(0xE1, append([]byte("Exif\x00\x00"), t.Bytes()...))
}

func segment(marker byte, payload []byte) []byte {
	s := []byte{0xFF, marker, 0, 0}
	binary.BigEndian.PutUint16(s[2:], uint16(len(payload)+2))
	return append(s, payload...)
}

func photoJPEG(t *testing.T, extra ...[]byte) (clean, tagged []byte) {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, picture(), nil); err != nil {
		t.Fatal(err)
	}
	clean = b.Bytes()
	tagged = append([]byte{}, clean[:2]...)
	for _, e := range extra {
		tagged = append(tagged, e...)
	}
	return clean, append(tagged, clean[2:]...)
}

func samePixels(t *testing.T, a, b []byte, decode func([]byte) (image.Image, error)) {
	t.Helper()
	ia, err := decode(a)
	if err != nil {
		t.Fatal(err)
	}
	ib, err := decode(b)
	if err != nil {
		t.Fatalf("stripped image does not decode: %v", err)
	}
	if ia.Bounds() != ib.Bounds() {
		t.Fatalf("bounds %v vs %v", ia.Bounds(), ib.Bounds())
	}
	for y := ia.Bounds().Min.Y; y < ia.Bounds().Max.Y; y++ {
		for x := ia.Bounds().Min.X; x < ia.Bounds().Max.X; x++ {
			if ia.At(x, y) != ib.At(x, y) {
				t.Fatalf("pixel %d,%d differs", x, y)
			}
		}
	}
}

func decJPEG(b []byte) (image.Image, error) { return jpeg.Decode(bytes.NewReader(b)) }
func decPNG(b []byte) (image.Image, error)  { return png.Decode(bytes.NewReader(b)) }

func TestJPEGLosesMetadataKeepsPixelsAndOrientation(t *testing.T) {
	icc := segment(0xE2, []byte("ICC_PROFILE\x00\x01\x01profile"))
	xmp := segment(0xE1, []byte("http://ns.adobe.com/xap/1.0/\x00<x:xmpmeta>GPSLatitude</x:xmpmeta>"))
	iptc := segment(0xED, []byte("Photoshop 3.0\x00 8BIM byline: Jane"))
	clean, tagged := photoJPEG(t, exifAPP1(6), xmp, iptc, icc)
	out, changed, err := Strip(tagged)
	if err != nil || !changed {
		t.Fatalf("Strip: %v %v", changed, err)
	}
	for _, leak := range []string{"GPS", "SecretPhone", "xmpmeta", "Jane", "8BIM"} {
		if bytes.Contains(out, []byte(leak)) {
			t.Errorf("%q survived", leak)
		}
	}
	if !bytes.Contains(out, []byte("ICC_PROFILE")) {
		t.Error("the colour profile was dropped")
	}
	if got := orientationOf(t, out); got != 6 {
		t.Errorf("orientation %d, want 6", got)
	}
	samePixels(t, clean, out, decJPEG)
	again, changed, err := Strip(out)
	if err != nil || changed || !bytes.Equal(again, out) {
		t.Errorf("not idempotent: changed=%v err=%v", changed, err)
	}
}

func orientationOf(t *testing.T, b []byte) int {
	t.Helper()
	for i := 2; i+4 < len(b) && b[i] == 0xFF; {
		n := int(binary.BigEndian.Uint16(b[i+2:]))
		if b[i+1] == 0xE1 {
			return exifOrientation(b[i+4 : i+2+n])
		}
		if b[i+1] == 0xDA {
			break
		}
		i += 2 + n
	}
	return 0
}

func TestJPEGWithoutOrientationGetsNoExif(t *testing.T) {
	clean, tagged := photoJPEG(t, exifAPP1(1))
	out, changed, err := Strip(tagged)
	if err != nil || !changed {
		t.Fatal(changed, err)
	}
	if !bytes.Equal(out, clean) {
		t.Errorf("want the untagged encoding back exactly")
	}
}

func TestCleanImagesAreUnchanged(t *testing.T) {
	clean, _ := photoJPEG(t)
	var p bytes.Buffer
	png.Encode(&p, picture())
	for name, b := range map[string][]byte{"jpeg": clean, "png": p.Bytes(), "text": []byte("GPS hello"), "empty": nil} {
		out, changed, err := Strip(b)
		if err != nil || changed || !bytes.Equal(out, b) {
			t.Errorf("%s: changed=%v err=%v", name, changed, err)
		}
	}
}

func chunk(typ string, data []byte) []byte {
	c := make([]byte, 8, 12+len(data))
	binary.BigEndian.PutUint32(c, uint32(len(data)))
	copy(c[4:], typ)
	c = append(c, data...)
	return binary.BigEndian.AppendUint32(c, crc32.ChecksumIEEE(c[4:]))
}

func TestPNGLosesTextAndExif(t *testing.T) {
	var p bytes.Buffer
	png.Encode(&p, picture())
	clean := p.Bytes()
	ihdrEnd := 8 + 12 + 13
	var tagged []byte
	tagged = append(tagged, clean[:ihdrEnd]...)
	tagged = append(tagged, chunk("tEXt", []byte("Author\x00Jane"))...)
	tagged = append(tagged, chunk("eXIf", exifAPP1(6)[10:])...)
	tagged = append(tagged, chunk("iCCP", []byte("profile\x00\x00x"))...)
	tagged = append(tagged, clean[ihdrEnd:]...)
	out, changed, err := Strip(tagged)
	if err != nil || !changed {
		t.Fatal(changed, err)
	}
	if bytes.Contains(out, []byte("Jane")) || bytes.Contains(out, []byte("GPS")) || !bytes.Contains(out, []byte("iCCP")) {
		t.Errorf("metadata or profile handling wrong")
	}
	samePixels(t, clean, out, decPNG)
}

// A damaged image that carries metadata is refused; one that carries none
// is kept as sent, since browsers render many damaged files.
func TestMalformedImages(t *testing.T) {
	clean, tagged := photoJPEG(t, exifAPP1(6))
	var p bytes.Buffer
	png.Encode(&p, picture())
	textPNG := append(append(append([]byte{}, p.Bytes()[:33]...), chunk("tEXt", []byte("Author\x00Jane"))...), p.Bytes()[33:]...)
	badCRC := append([]byte{}, textPNG...)
	badCRC[8+12+13-1] ^= 1
	for name, b := range map[string][]byte{
		"jpeg cut in a segment": tagged[:20],
		"jpeg bad length":       append([]byte{0xFF, 0xD8, 0xFF, 0xE1, 0xFF, 0xFF}, tagged[2:]...),
		"png bad crc":           badCRC,
		"webp bad size":         []byte("RIFF\xff\xff\x00\x00WEBPVP8XEXIF"),
	} {
		if _, _, err := Strip(b); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: err %v", name, err)
		}
	}
	for name, b := range map[string][]byte{
		"jpeg bad length": append([]byte{0xFF, 0xD8, 0xFF, 0xE0, 0xFF, 0xFF}, clean[2:]...),
		"png cut":         p.Bytes()[:30],
		// The 1×1 PNG the e2e suites upload: its IDAT length runs past the end.
		"png short idat": []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89\x00\x00\x00\rIDATx\x9cc`\xf8\xcf\xc0\xf0\x1f\x00\x05\x00\x02\x01\xe2\xb1\xe3\xb3\x00\x00\x00\x00IEND\xaeB`\x82"),
	} {
		out, changed, err := Strip(b)
		if err != nil || changed || !bytes.Equal(out, b) {
			t.Errorf("%s: changed=%v err=%v", name, changed, err)
		}
	}
}

func webpChunk(typ string, data []byte) []byte {
	c := []byte(typ)
	c = binary.LittleEndian.AppendUint32(c, uint32(len(data)))
	c = append(c, data...)
	if len(data)%2 == 1 {
		c = append(c, 0)
	}
	return c
}

func riff(chunks ...[]byte) []byte {
	body := []byte("WEBP")
	for _, c := range chunks {
		body = append(body, c...)
	}
	return append(binary.LittleEndian.AppendUint32([]byte("RIFF"), uint32(len(body))), body...)
}

func TestWebPLosesExifAndXMP(t *testing.T) {
	vp8x := webpChunk("VP8X", []byte{0x20 | 0x08 | 0x04, 0, 0, 0, 7, 0, 0, 5, 0, 0})
	iccp := webpChunk("ICCP", []byte("profile"))
	img := webpChunk("VP8L", []byte("\x2f pixels go here"))
	tagged := riff(vp8x, iccp, img, webpChunk("EXIF", exifAPP1(6)[10:]), webpChunk("XMP ", []byte("<x:xmpmeta>GPS</x:xmpmeta>")))
	out, changed, err := Strip(tagged)
	if err != nil || !changed {
		t.Fatal(changed, err)
	}
	wantVP8X := webpChunk("VP8X", []byte{0x20, 0, 0, 0, 7, 0, 0, 5, 0, 0})
	if want := riff(wantVP8X, iccp, img); !bytes.Equal(out, want) {
		t.Errorf("got  %q\nwant %q", out, want)
	}
}
