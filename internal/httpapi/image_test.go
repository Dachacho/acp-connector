package httpapi

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
)

func TestPreviewOnlyRoots(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	tmp := filepath.Join(home, "temp")
	extra := filepath.Join(home, "exports")
	for _, d := range []string{tmp, extra} {
		if err := os.Mkdir(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("TMPDIR", tmp)
	srv, _ := newOpenTestServer(t, []string{}, nil)
	srv.imageRoots = previewRoots([]string{extra, home, "/"}, true)
	// Keep test files independent of whether the host runs tests under /tmp.
	roots := srv.imageRoots[:0]
	for _, root := range srv.imageRoots {
		if root != resolveCWD("/tmp") {
			roots = append(roots, root)
		}
	}
	srv.imageRoots = roots
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, 3, 2))); err != nil {
		t.Fatal(err)
	}
	write := func(name string, data []byte) string {
		t.Helper()
		path := filepath.Join(home, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	check := func(path string, status int, diagnose bool) string {
		t.Helper()
		q := url.Values{"target": {path}}
		if diagnose {
			q.Set("check", "1")
		}
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7337/api/image?"+q.Encode(), nil)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("%s got %d, want %d: %.150s", path, rec.Code, status, rec.Body.String())
		}
		if status == 200 && (!bytes.Equal(rec.Body.Bytes(), buf.Bytes()) || rec.Header().Get("Content-Type") != "image/png") {
			t.Fatal("incorrect preview")
		}
		if diagnose && status == 204 && rec.Body.Len() != 0 {
			t.Fatal("diagnostic returned image bytes")
		}
		return rec.Body.String()
	}
	for _, dir := range []string{".codex/generated_images", ".gemini/.acp-appdata/brain", ".gemini/agy-appdata/brain", ".gemini/antigravity-cli/brain", "temp", "exports"} {
		path := write(dir+"/sub/plot.PNG", buf.Bytes())
		check(path, 200, false)
		check(path, 204, true)
		if getFile(t, srv, path, "").Code != 403 || postOpen(t, srv, path, "").Code != 403 {
			t.Fatalf("non-preview access granted for %s", path)
		}
	}
	private := write(".ssh/private.png", buf.Bytes())
	if check(private, 403, false) != check(private+".missing", 403, false) {
		t.Fatal("outside paths disclose file existence")
	}
	link := filepath.Join(tmp, "escape.png")
	if err := os.Symlink(private, link); err != nil {
		t.Fatal(err)
	}
	check(link, 403, false)
	hard := filepath.Join(tmp, "hard.png")
	if err := os.Link(private, hard); err != nil {
		t.Fatal(err)
	}
	check(hard, 403, false)
	check(write("temp/fake.png", []byte("secret")), 415, false)
	check(write("temp/script.svg", []byte("<svg/>")), 415, false)
	check(write("temp/wrong.jpg", buf.Bytes()), 415, false)
	check(write("temp/big.gif", []byte("GIF89a\xff\xff\xff\xff\x00\x00\x00")), 413, false)
	large := write("temp/big.png", buf.Bytes())
	if err := os.Truncate(large, maxPreviewBytes+1); err != nil {
		t.Fatal(err)
	}
	check(large, 413, true)
	check(write("temp/zero.gif", []byte("GIF89a\x00\x00\x01\x00\x00\x00\x00")), 415, false)
	for _, chunk := range []string{
		"VP8 \x0a\x00\x00\x00\x01\x00\x00\x9d\x01\x2a\x01\x00\x01\x00", // interframe
		"VP8X\x0a\x00\x00\x00\x00\x00\x00\x00\x00",                     // truncated
		"VP8L\x05\x00\x00\x00\x2f\x00\x00\x00",                         // truncated
	} {
		check(write("temp/bad.webp", []byte("RIFF\x16\x00\x00\x00WEBP"+chunk)), 415, false)
	}

	srv.imageRoots = previewRoots([]string{extra}, false)
	check(filepath.Join(tmp, "sub/plot.PNG"), 403, false)
	check(filepath.Join(home, ".codex/generated_images/sub/plot.PNG"), 403, true)
	check(filepath.Join(extra, "sub/plot.PNG"), 200, false)

	// BMP remains project-only and uses a signed height for top-down storage.
	bmp := make([]byte, 54)
	copy(bmp, "BM")
	le := binary.LittleEndian
	le.PutUint32(bmp[14:], 40)
	le.PutUint32(bmp[18:], 4096)
	le.PutUint32(bmp[22:], 0xfffff400) // -3072, exactly the pixel limit
	check(write("exports/test.bmp", bmp), 415, true)
	srv.projectRoots = []string{resolveCWD(extra)}
	check(write("exports/test.bmp", bmp), 204, true)
	le.PutUint32(bmp[18:], 4097)
	check(write("exports/test.bmp", bmp), 413, true)
}

func TestWebPPreviewDimensions(t *testing.T) {
	for _, tc := range []struct {
		chunk string
		data  []byte
	}{
		{"VP8 ", []byte{0, 0, 0, 0x9d, 1, 0x2a, 0x01, 0x04, 0x02, 0x03}},
		{"VP8L", []byte{0x2f, 0, 0x44, 0xc0, 0}},
		{"VP8X", []byte{0, 0, 0, 0, 0, 4, 0, 1, 3, 0}},
	} {
		t.Run(tc.chunk, func(t *testing.T) {
			header := append([]byte("RIFF\x16\x00\x00\x00WEBP"+tc.chunk+"\x0a\x00\x00\x00"), tc.data...)
			path := filepath.Join(t.TempDir(), "test.webp")
			if err := os.WriteFile(path, header, 0600); err != nil {
				t.Fatal(err)
			}
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			kind, w, h := rasterHeader(f)
			if kind != "image/webp" || w != 1025 || h != 770 {
				t.Fatalf("got %s %dx%d", kind, w, h)
			}
		})
	}
}
