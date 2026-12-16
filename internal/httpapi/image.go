package httpapi

import (
	"encoding/binary"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const (
	unavailableImage = "Image not found or outside the allowed image folders."
	maxPreviewBytes  = 20 << 20
	maxPreviewPixels = 12_582_912 // 48 MiB at four bytes per pixel
)

// Keep these separate from openRoots: preview permission must never let
// /api/file or /api/open read or launch arbitrary provider files.
func previewRoots(extra []string, defaults bool) []string {
	var roots []string
	if home, err := os.UserHomeDir(); defaults && err == nil {
		home = resolveCWD(home)
		// Match canonical targets against literal subdirectories. A symlink
		// replacing a provider directory cannot grant access to its destination.
		for _, dir := range []string{
			".codex/generated_images", ".gemini/.acp-appdata/brain",
			".gemini/agy-appdata/brain", ".gemini/antigravity-cli/brain",
			".gemini/antigravity/brain",
		} {
			roots = append(roots, filepath.Join(home, dir))
		}
	}
	if defaults {
		extra = append([]string{os.TempDir(), "/tmp"}, extra...)
	}
	for _, dir := range extra {
		if !filepath.IsAbs(dir) {
			continue
		}
		if root, ok := canonicalizeExistingPath(dir); ok && unsafeThreadCWD(root) == nil {
			roots = append(roots, root)
		}
	}
	return roots
}

func imageRoot(path string, roots []string) string {
	for _, root := range roots {
		if pathWithin(root, path) {
			return root
		}
	}
	return ""
}

var projectImageTypes = map[string]string{
	".ico": "image/x-icon", ".avif": "image/avif", ".svg": "image/svg+xml",
}

func (s *Server) handleImage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	path, _, _, err := resolveOpenTargetRange(q.Get("target"), q.Get("cwd"))
	if err != nil {
		// A caller must not be able to distinguish inaccessible paths from missing ones.
		writeError(w, http.StatusForbidden, unavailableImage)
		return
	}
	root := imageRoot(path, s.openRoots())
	project := root != ""
	if !project {
		root = imageRoot(path, s.imageRoots)
	}
	if root == "" {
		writeError(w, http.StatusForbidden, unavailableImage)
		return
	}
	// Keep the open confined even if a temporary subdirectory is replaced
	// by a symlink after path resolution.
	dir, err := os.OpenRoot(root)
	if err != nil {
		writeError(w, http.StatusForbidden, "Cannot open image folder.")
		return
	}
	defer dir.Close()
	rel, err := filepath.Rel(root, path)
	if err != nil {
		writeOpenTargetError(w, err)
		return
	}
	info, err := dir.Stat(rel)
	if err != nil {
		writeOpenTargetError(w, err)
		return
	}
	if info.IsDir() && project {
		writeError(w, http.StatusUnsupportedMediaType, "Expected an image file.")
		return
	}
	if !info.Mode().IsRegular() {
		writeError(w, http.StatusForbidden, "Image must be a regular file.")
		return
	}
	f, err := dir.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		writeError(w, http.StatusForbidden, "Cannot open image.")
		return
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(info, actual) || !actual.Mode().IsRegular() {
		writeError(w, http.StatusForbidden, "Image changed while opening.")
		return
	}
	if !project {
		st, ok := actual.Sys().(*syscall.Stat_t)
		if !ok || int(st.Uid) != os.Getuid() || st.Nlink != 1 {
			writeError(w, http.StatusForbidden, "Outside projects, only your own single-link images can be previewed.")
			return
		}
	}
	if actual.Size() > maxPreviewBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "Image exceeds the 20 MiB preview limit.")
		return
	}
	ext := strings.ToLower(filepath.Ext(path))
	mime := ""
	if project {
		mime = projectImageTypes[ext]
	}
	if mime == "" {
		kind, width, height := rasterHeader(f)
		expected := imageExtensions[kind]
		if project && kind == "image/bmp" {
			expected = ".bmp"
		}
		switch ext {
		case ".jpeg":
			ext = ".jpg"
		case ".apng":
			ext = ".png"
		}
		if expected == "" || expected != ext {
			writeError(w, http.StatusUnsupportedMediaType, "Expected a valid PNG, JPEG, GIF or WebP image with a matching extension.")
			return
		}
		if width <= 0 || height <= 0 {
			writeError(w, http.StatusUnsupportedMediaType, "Invalid image dimensions.")
			return
		}
		if width > maxPreviewPixels/height {
			writeError(w, http.StatusRequestEntityTooLarge, "Image exceeds the 12.6 megapixel preview limit.")
			return
		}
		mime = kind
	}
	if q.Get("check") == "1" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// Even when navigated to directly, project SVGs must never run scripts.
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")
	w.Header().Set("Content-Type", mime)
	w.Header().Set("Cache-Control", "private, no-store")
	http.ServeContent(w, r, path, actual.ModTime(), io.NewSectionReader(f, 0, actual.Size()))
}

// Read dimensions without allocating a pixel buffer. Bound JPEG metadata scans.
func rasterHeader(f *os.File) (string, int, int) {
	var b [30]byte
	n, err := f.ReadAt(b[:], 0)
	if err != nil && err != io.EOF {
		return "", 0, 0
	}
	le := binary.LittleEndian
	if n >= 26 && string(b[:2]) == "BM" {
		// BITMAPCOREHEADER uses unsigned 16-bit dimensions. Later DIB
		// headers use signed 32-bit fields, with negative height for top-down.
		switch size := le.Uint32(b[14:]); {
		case size == 12:
			return "image/bmp", int(le.Uint16(b[18:])), int(le.Uint16(b[20:]))
		case size >= 40:
			h := int(int32(le.Uint32(b[22:])))
			if h < 0 {
				h = -h
			}
			return "image/bmp", int(int32(le.Uint32(b[18:]))), h
		}
	}
	if n >= 25 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP" {
		// WebP stores canvas dimensions in the first VP8, VP8L or VP8X chunk.
		switch string(b[12:16]) {
		case "VP8 ":
			if n >= 30 && b[20]&1 == 0 && string(b[23:26]) == "\x9d\x01\x2a" {
				return "image/webp", int(le.Uint16(b[26:]) & 0x3fff), int(le.Uint16(b[28:]) & 0x3fff)
			}
		case "VP8L":
			if b[20] == 0x2f && b[24]&0xe0 == 0 {
				bits := le.Uint32(b[21:])
				return "image/webp", int(bits&0x3fff) + 1, int((bits>>14)&0x3fff) + 1
			}
		case "VP8X":
			if n < 30 {
				return "", 0, 0
			}
			return "image/webp", int(le.Uint32(b[24:])&0xffffff) + 1, int(le.Uint32(b[26:])>>8) + 1
		}
		return "", 0, 0
	}
	cfg, format, err := image.DecodeConfig(io.NewSectionReader(f, 0, 1<<20))
	if err != nil {
		return "", 0, 0
	}
	return "image/" + format, cfg.Width, cfg.Height
}
