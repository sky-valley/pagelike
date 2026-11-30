package imagemeta

import (
	"bytes"
	"image/png"
	"os"
	"testing"
)

// TestWriteHarnessFixtures regenerates the harness's tagged photos:
// PAGELIKE_WRITE_FIXTURES=1 go test ./internal/imagemeta -run Fixtures
func TestWriteHarnessFixtures(t *testing.T) {
	if os.Getenv("PAGELIKE_WRITE_FIXTURES") == "" {
		t.Skip("set PAGELIKE_WRITE_FIXTURES=1 to regenerate")
	}
	_, tagged := photoJPEG(t, exifAPP1(6), segment(0xE1, []byte("http://ns.adobe.com/xap/1.0/\x00<x:xmpmeta>GPSLatitude</x:xmpmeta>")))
	var p bytes.Buffer
	png.Encode(&p, picture())
	clean := p.Bytes()
	tp := append(append(append([]byte{}, clean[:33]...), chunk("tEXt", []byte("GPSPosition\x0051.5007 N 0.1246 W"))...), clean[33:]...)
	dir := "../../harness/cases/protocol/testdata/"
	for name, b := range map[string][]byte{"photo-gps.jpg": tagged, "photo-text.png": tp, "photo-cut.jpg": tagged[:20]} {
		if err := os.WriteFile(dir+name, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
