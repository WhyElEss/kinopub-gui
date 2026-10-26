package web

import (
	"bytes"
	"encoding/binary"
	"io/fs"
	"os"
	"strings"
	"testing"
)

// Safari builds its Favorites tile from the root page's apple-touch-icon; with
// only the SVG favicon to go on it draws a letter instead. The icons live in
// public/ (Vite copies them into dist/) and the committed dist must carry them.
func TestIconsInDist(t *testing.T) {
	dist := Dist()
	sizes := map[string]uint32{"favicon-32.png": 32, "apple-touch-icon.png": 180}
	for name, want := range sizes {
		b, err := fs.ReadFile(dist, name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if w, h := binary.BigEndian.Uint32(b[16:20]), binary.BigEndian.Uint32(b[20:24]); w != want || h != want {
			t.Errorf("%s is %dx%d, want %dx%d", name, w, h, want, want)
		}
	}
	ico, err := fs.ReadFile(dist, "favicon.ico")
	if err != nil || len(ico) < 6 || binary.LittleEndian.Uint32(ico[0:4]) != 0x00010000 {
		t.Errorf("favicon.ico is missing or not an ICO (err %v)", err)
	}

	// A `make web` rebuild must not drop or change them.
	for _, name := range []string{"favicon-32.png", "apple-touch-icon.png", "favicon.ico"} {
		src, err := os.ReadFile("public/" + name)
		if err != nil {
			t.Fatalf("public/%s: %v", name, err)
		}
		built, _ := fs.ReadFile(dist, name)
		if !bytes.Equal(src, built) {
			t.Errorf("dist/%s differs from public/%s", name, name)
		}
	}

	for _, page := range []string{"index.html", "dist/index.html"} {
		html, err := os.ReadFile(page)
		if err != nil {
			t.Fatal(err)
		}
		for _, tag := range []string{
			`<link rel="icon" type="image/png" sizes="32x32" href="./favicon-32.png" />`,
			`<link rel="apple-touch-icon" sizes="180x180" href="./apple-touch-icon.png" />`,
		} {
			if !strings.Contains(string(html), tag) {
				t.Errorf("%s lacks %s", page, tag)
			}
		}
	}
}
