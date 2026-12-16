package httpapi

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Dachacho/acp-connector/web"
)

// rawStaticGet calls the static handler directly so transparent client-side
// decompression never hides the wire representation.
func rawStaticGet(t *testing.T, method, path string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://example.test/", nil)
	req.URL.Path = path
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	rec := httptest.NewRecorder()
	(&Server{}).handleStatic(rec, req)
	return rec
}

func gunzip(t *testing.T, data []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("gunzip: %v", err)
	}
	return out
}

func TestStaticGzipNegotiation(t *testing.T) {
	for _, tc := range []struct {
		path, asset, contentType string
	}{
		{"/", "index.html", "text/html"},
		{"/index.html", "index.html", "text/html"},
		{"/style.css", "style.css", "text/css"},
		{"/js/main.js", "js/main.js", "text/javascript"},
		{"/js/state.js", "js/state.js", "text/javascript"},
		{"/fonts/geist-LICENSE.txt", "fonts/geist-LICENSE.txt", "text/plain"},
		{"/fonts/jetbrains-mono-LICENSE.txt", "fonts/jetbrains-mono-LICENSE.txt", "text/plain"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			want, err := web.Assets.ReadFile(tc.asset)
			if err != nil {
				t.Fatalf("read embedded %s: %v", tc.asset, err)
			}

			gz := rawStaticGet(t, http.MethodGet, tc.path, map[string]string{"Accept-Encoding": "br, gzip;q=0.8"})
			if gz.Code != http.StatusOK {
				t.Fatalf("gzip status = %d", gz.Code)
			}
			h := gz.Header()
			if h.Get("Content-Encoding") != "gzip" || h.Get("Vary") != "Accept-Encoding" {
				t.Fatalf("gzip headers = encoding %q vary %q", h.Get("Content-Encoding"), h.Get("Vary"))
			}
			if !strings.Contains(h.Get("Content-Type"), tc.contentType) || h.Get("Cache-Control") != "no-cache" {
				t.Errorf("gzip type/cache = %q/%q", h.Get("Content-Type"), h.Get("Cache-Control"))
			}
			if h.Get("Content-Length") != strconv.Itoa(gz.Body.Len()) {
				t.Errorf("Content-Length = %q, body %d", h.Get("Content-Length"), gz.Body.Len())
			}
			if gz.Body.Len() >= len(want) {
				t.Errorf("gzip body %d bytes not smaller than raw %d", gz.Body.Len(), len(want))
			}
			if got := gunzip(t, gz.Body.Bytes()); !bytes.Equal(got, want) {
				t.Fatal("decompressed body differs from embedded asset")
			}

			for _, accept := range []string{"", "identity", "gzip;q=0", "deflate, br", "*;q=0"} {
				plain := rawStaticGet(t, http.MethodGet, tc.path, map[string]string{"Accept-Encoding": accept})
				if plain.Code != http.StatusOK || plain.Header().Get("Content-Encoding") != "" {
					t.Fatalf("Accept-Encoding %q: status %d encoding %q", accept, plain.Code, plain.Header().Get("Content-Encoding"))
				}
				if plain.Header().Get("Vary") != "Accept-Encoding" {
					t.Errorf("Accept-Encoding %q: Vary = %q", accept, plain.Header().Get("Vary"))
				}
				if !bytes.Equal(plain.Body.Bytes(), want) {
					t.Fatalf("Accept-Encoding %q: identity body differs", accept)
				}
				if plain.Header().Get("ETag") == h.Get("ETag") {
					t.Errorf("identity and gzip share strong ETag %q", h.Get("ETag"))
				}
			}
		})
	}
}

func TestStaticETagNotModified(t *testing.T) {
	first := rawStaticGet(t, http.MethodGet, "/js/main.js", nil)
	etag := first.Header().Get("ETag")
	if first.Code != http.StatusOK || !strings.HasPrefix(etag, `"`) || !strings.HasSuffix(etag, `"`) {
		t.Fatalf("first response = %d etag %q", first.Code, etag)
	}
	gzFirst := rawStaticGet(t, http.MethodGet, "/js/main.js", map[string]string{"Accept-Encoding": "gzip"})
	gzETag := gzFirst.Header().Get("ETag")

	for _, tc := range []struct {
		name, inm, accept string
		want              int
	}{
		{"exact", etag, "", http.StatusNotModified},
		{"weak", "W/" + etag, "", http.StatusNotModified},
		{"list", `"nope", ` + etag, "", http.StatusNotModified},
		{"star", "*", "", http.StatusNotModified},
		{"gzip tag", gzETag, "gzip", http.StatusNotModified},
		{"cross representation", etag, "gzip", http.StatusNotModified},
		{"mismatch", `"deadbeef"`, "", http.StatusOK},
		{"other asset", rawStaticGet(t, http.MethodGet, "/style.css", nil).Header().Get("ETag"), "", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := rawStaticGet(t, http.MethodGet, "/js/main.js", map[string]string{
				"If-None-Match": tc.inm, "Accept-Encoding": tc.accept,
			})
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
			if rec.Header().Get("ETag") == "" {
				t.Error("missing ETag")
			}
			if tc.want == http.StatusNotModified {
				if rec.Body.Len() != 0 {
					t.Errorf("304 body = %d bytes, want 0", rec.Body.Len())
				}
				if rec.Header().Get("Content-Encoding") != "" || rec.Header().Get("Content-Length") != "" {
					t.Errorf("304 carried encoding %q / length %q", rec.Header().Get("Content-Encoding"), rec.Header().Get("Content-Length"))
				}
				if rec.Header().Get("Cache-Control") != "no-cache" {
					t.Errorf("304 Cache-Control = %q", rec.Header().Get("Cache-Control"))
				}
			}
		})
	}
}

func TestStaticFontsImmutable(t *testing.T) {
	for _, path := range []string{"/fonts/geist.woff2", "/fonts/jetbrains-mono.woff2"} {
		rec := rawStaticGet(t, http.MethodGet, path, map[string]string{"Accept-Encoding": "gzip"})
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d", path, rec.Code)
		}
		h := rec.Header()
		if h.Get("Cache-Control") != "public, max-age=31536000, immutable" {
			t.Errorf("%s Cache-Control = %q", path, h.Get("Cache-Control"))
		}
		if h.Get("Content-Encoding") != "" || h.Get("Vary") != "" {
			t.Errorf("%s was gzipped: encoding %q vary %q", path, h.Get("Content-Encoding"), h.Get("Vary"))
		}
		if h.Get("Content-Type") != "font/woff2" || !bytes.HasPrefix(rec.Body.Bytes(), []byte("wOF2")) {
			t.Errorf("%s type %q / magic mismatch", path, h.Get("Content-Type"))
		}
		again := rawStaticGet(t, http.MethodGet, path, map[string]string{"If-None-Match": h.Get("ETag")})
		if again.Code != http.StatusNotModified || again.Body.Len() != 0 {
			t.Errorf("%s revalidation = %d with %d bytes", path, again.Code, again.Body.Len())
		}
	}
}

func TestStaticHeadAndFavicon(t *testing.T) {
	head := rawStaticGet(t, http.MethodHead, "/style.css", map[string]string{"Accept-Encoding": "gzip"})
	if head.Code != http.StatusOK || head.Body.Len() != 0 || head.Header().Get("Content-Length") == "" {
		t.Errorf("HEAD = %d body %d length %q", head.Code, head.Body.Len(), head.Header().Get("Content-Length"))
	}
	fav := rawStaticGet(t, http.MethodGet, "/favicon.ico", nil)
	if fav.Code != http.StatusNoContent || fav.Body.Len() != 0 {
		t.Errorf("favicon = %d body %d", fav.Code, fav.Body.Len())
	}
	missing := rawStaticGet(t, http.MethodGet, "/js/does-not-exist.js", nil)
	if missing.Code != http.StatusInternalServerError {
		t.Errorf("missing module = %d, want 500 (unchanged behavior)", missing.Code)
	}
}

func TestStaticRejectsTraversal(t *testing.T) {
	for _, path := range []string{
		"/js/../index.html",
		"/js/..",
		"/js/.",
		"/js/state.js/extra",
		"/js/",
		"/js/nested/state.js",
		`/js/..\index.html`,
		`/js/sub\state.js`,
		"/js/state.css",
		"/js/state.js.map",
		"/fonts/geist.ttf",
		"/fonts/../index.html",
		"/fonts/",
		"/web/index.html",
		"/embed.go",
		"/tests/harness.mjs",
		"/app.js",
		"/style.css/",
	} {
		rec := rawStaticGet(t, http.MethodGet, path, map[string]string{"Accept-Encoding": "gzip"})
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, rec.Code)
		}
		if rec.Header().Get("ETag") != "" || rec.Header().Get("Content-Encoding") != "" {
			t.Errorf("GET %s leaked asset headers", path)
		}
	}
}

func TestAcceptsGzip(t *testing.T) {
	for _, tc := range []struct {
		header string
		want   bool
	}{
		{"", false},
		{"gzip", true},
		{"GZIP", true},
		{"x-gzip", true},
		{"deflate, gzip;q=0.5", true},
		{"gzip;q=0", false},
		{"gzip; q=0.0", false},
		{"*", true},
		{"*;q=0", false},
		{"*, gzip;q=0", false},
		{"gzip;q=0, *", false},
		{"br, identity", false},
		{"gzip;q=bogus", false},
	} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		if tc.header != "" {
			req.Header.Set("Accept-Encoding", tc.header)
		}
		if got := acceptsGzip(req); got != tc.want {
			t.Errorf("acceptsGzip(%q) = %v, want %v", tc.header, got, tc.want)
		}
	}
}

// Through the full server: the static route must be unaffected by the API
// compression middleware and must keep working for the real HTTP client.
func TestStaticThroughServer304(t *testing.T) {
	env := newTestEnv(t, "")
	resp := env.do(t, http.MethodGet, "/style.css", nil, "")
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	etag := resp.Header.Get("ETag")
	if resp.StatusCode != http.StatusOK || etag == "" {
		t.Fatalf("first = %d etag %q", resp.StatusCode, etag)
	}
	again := env.doWithHeaders(t, http.MethodGet, "/style.css", nil, "", map[string]string{"If-None-Match": etag})
	body, _ := io.ReadAll(again.Body)
	again.Body.Close()
	if again.StatusCode != http.StatusNotModified || len(body) != 0 {
		t.Fatalf("revalidate = %d with %d bytes", again.StatusCode, len(body))
	}
}

func TestStaticPWAAssets(t *testing.T) {
	for _, tc := range []struct {
		path, contentType, cacheControl string
		compress                        bool
	}{
		{"/manifest.webmanifest", "application/manifest+json; charset=utf-8", staticCacheRevalidate, true},
		{"/sw.js", "text/javascript; charset=utf-8", staticCacheRevalidate, true},
		{"/icon.svg", "image/svg+xml", staticCacheImmutable, true},
		{"/icon-192.png", "image/png", staticCacheImmutable, false},
		{"/icon-512.png", "image/png", staticCacheImmutable, false},
	} {
		t.Run(tc.path, func(t *testing.T) {
			rec := rawStaticGet(t, http.MethodGet, tc.path, nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s = %d, want 200", tc.path, rec.Code)
			}
			h := rec.Header()
			if h.Get("Content-Type") != tc.contentType {
				t.Errorf("Content-Type = %q, want %q", h.Get("Content-Type"), tc.contentType)
			}
			if h.Get("Cache-Control") != tc.cacheControl {
				t.Errorf("Cache-Control = %q, want %q", h.Get("Cache-Control"), tc.cacheControl)
			}
			if rec.Body.Len() == 0 {
				t.Fatal("empty body")
			}
			if tc.compress {
				gz := rawStaticGet(t, http.MethodGet, tc.path, map[string]string{"Accept-Encoding": "gzip"})
				if gz.Code != http.StatusOK || gz.Header().Get("Content-Encoding") != "gzip" {
					t.Errorf("gzip response = %d encoding %q", gz.Code, gz.Header().Get("Content-Encoding"))
				}
			}
		})
	}

	manifest := rawStaticGet(t, http.MethodGet, "/manifest.webmanifest", nil)
	var doc struct {
		Name       string `json:"name"`
		ShortName  string `json:"short_name"`
		StartURL   string `json:"start_url"`
		Scope      string `json:"scope"`
		Display    string `json:"display"`
		ThemeColor string `json:"theme_color"`
		Icons      []struct {
			Src   string `json:"src"`
			Sizes string `json:"sizes"`
			Type  string `json:"type"`
		} `json:"icons"`
	}
	if err := json.Unmarshal(manifest.Body.Bytes(), &doc); err != nil {
		t.Fatalf("manifest is not valid JSON: %v", err)
	}
	if doc.Name == "" || doc.ShortName == "" || doc.StartURL != "/" || doc.Scope != "/" || doc.Display != "standalone" {
		t.Errorf("manifest fields = %+v", doc)
	}
	if len(doc.Icons) != 3 {
		t.Errorf("manifest icons = %d, want 3", len(doc.Icons))
	}

	pngMagic := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	for _, path := range []string{"/icon-192.png", "/icon-512.png"} {
		rec := rawStaticGet(t, http.MethodGet, path, nil)
		if !bytes.HasPrefix(rec.Body.Bytes(), pngMagic) {
			t.Errorf("%s body is not a PNG", path)
		}
	}
}

func gzipNewReader(data []byte) (io.Reader, error) {
	return gzip.NewReader(bytes.NewReader(data))
}
