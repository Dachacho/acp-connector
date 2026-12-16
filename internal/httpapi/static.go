package httpapi

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/Dachacho/acp-connector/web"
)

const (
	staticCacheRevalidate = "no-cache"
	staticCacheImmutable  = "public, max-age=31536000, immutable"
)

// staticAsset is one embedded file prepared once per process: raw bytes, an
// optional pre-compressed gzip variant, and an ETag per representation.
type staticAsset struct {
	contentType  string
	cacheControl string
	raw          []byte
	rawLen       string
	etag         string
	gz           []byte // nil when the asset is not worth compressing
	gzLen        string
	gzETag       string
}

var (
	staticOnce   sync.Once
	staticAssets map[string]*staticAsset
)

// loadStaticAssets reads every servable embedded asset exactly once. Text
// assets are gzipped with BestCompression up front so requests never pay for
// compression; woff2 fonts are already compressed and are served as-is.
func loadStaticAssets() map[string]*staticAsset {
	staticOnce.Do(func() {
		assets := make(map[string]*staticAsset)
		add := func(name, contentType, cacheControl string, compress bool) {
			raw, err := web.Assets.ReadFile(name)
			if err != nil {
				return
			}
			sum := sha256.Sum256(raw)
			tag := hex.EncodeToString(sum[:8])
			asset := &staticAsset{
				contentType:  contentType,
				cacheControl: cacheControl,
				raw:          raw,
				rawLen:       strconv.Itoa(len(raw)),
				etag:         `"` + tag + `"`,
			}
			if compress {
				if gz := gzipBytes(raw); gz != nil && len(gz) < len(raw) {
					asset.gz = gz
					asset.gzLen = strconv.Itoa(len(gz))
					// Strong ETags must differ per content-coding (RFC 9110 §8.8.3).
					asset.gzETag = `"` + tag + `-gzip"`
				}
			}
			assets[name] = asset
		}
		add("index.html", "text/html; charset=utf-8", staticCacheRevalidate, true)
		add("style.css", "text/css; charset=utf-8", staticCacheRevalidate, true)
		add("manifest.webmanifest", "application/manifest+json; charset=utf-8", staticCacheRevalidate, true)
		add("sw.js", "text/javascript; charset=utf-8", staticCacheRevalidate, true)
		add("icon.svg", "image/svg+xml", staticCacheImmutable, true)
		add("icon-192.png", "image/png", staticCacheImmutable, false)
		add("icon-512.png", "image/png", staticCacheImmutable, false)
		if names, err := fs.Glob(web.Assets, "js/*.js"); err == nil {
			for _, name := range names {
				add(name, "text/javascript; charset=utf-8", staticCacheRevalidate, true)
			}
		}
		if names, err := fs.Glob(web.Assets, "fonts/*-LICENSE.txt"); err == nil {
			for _, name := range names {
				add(name, "text/plain; charset=utf-8", staticCacheRevalidate, true)
			}
		}
		if names, err := fs.Glob(web.Assets, "fonts/*.woff2"); err == nil {
			for _, name := range names {
				add(name, "font/woff2", staticCacheImmutable, false)
			}
		}
		staticAssets = assets
	})
	return staticAssets
}

func gzipBytes(raw []byte) []byte {
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil
	}
	if _, err := zw.Write(raw); err != nil {
		return nil
	}
	if err := zw.Close(); err != nil {
		return nil
	}
	return buf.Bytes()
}

// staticAssetName maps a request path to an embedded asset name, applying the
// same strict allow-list as before: flat single-segment /js/*.js modules, two
// fonts and their licenses, the stylesheet, and the index page.
func staticAssetName(path string) (string, bool) {
	switch {
	case path == "/" || path == "/index.html":
		return "index.html", true
	case strings.HasPrefix(path, "/js/"):
		// Native ES modules are served as flat, single-segment files only:
		// no subdirectories, no dot-segments, so the embed FS cannot be walked.
		asset := strings.TrimPrefix(path, "/js/")
		if asset == "" || asset == "." || asset == ".." ||
			strings.ContainsAny(asset, `/\`) || !strings.HasSuffix(asset, ".js") {
			return "", false
		}
		return "js/" + asset, true
	case path == "/fonts/geist.woff2" || path == "/fonts/jetbrains-mono.woff2",
		path == "/fonts/geist-LICENSE.txt" || path == "/fonts/jetbrains-mono-LICENSE.txt":
		return strings.TrimPrefix(path, "/"), true
	case path == "/style.css":
		return "style.css", true
	case path == "/manifest.webmanifest":
		return "manifest.webmanifest", true
	case path == "/sw.js":
		return "sw.js", true
	case path == "/icon.svg":
		return "icon.svg", true
	case path == "/icon-192.png":
		return "icon-192.png", true
	case path == "/icon-512.png":
		return "icon-512.png", true
	}
	return "", false
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/favicon.ico" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	name, ok := staticAssetName(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	asset := loadStaticAssets()[name]
	if asset == nil {
		writeError(w, http.StatusInternalServerError, "asset unavailable: "+name)
		return
	}

	body, length, etag := asset.raw, asset.rawLen, asset.etag
	header := w.Header()
	if asset.gz != nil {
		header.Set("Vary", "Accept-Encoding")
		if acceptsGzip(r) {
			body, length, etag = asset.gz, asset.gzLen, asset.gzETag
			header.Set("Content-Encoding", "gzip")
		}
	}
	header.Set("Content-Type", asset.contentType)
	header.Set("Cache-Control", asset.cacheControl)
	header.Set("ETag", etag)

	if inm := r.Header.Get("If-None-Match"); inm != "" && etagMatches(inm, asset) {
		// 304 carries validators and caching headers but never a body.
		header.Del("Content-Encoding")
		header.Del("Content-Type")
		w.WriteHeader(http.StatusNotModified)
		return
	}
	header.Set("Content-Length", length)
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

// etagMatches applies the weak comparison If-None-Match requires (RFC 9110
// §13.1.2). Either representation's tag counts: both name the same content.
func etagMatches(header string, asset *staticAsset) bool {
	for header != "" {
		var tag string
		tag, header, _ = strings.Cut(header, ",")
		tag = strings.TrimSpace(tag)
		if tag == "*" {
			return true
		}
		tag = strings.TrimPrefix(tag, "W/")
		if tag == "" {
			continue
		}
		if tag == asset.etag || (asset.gzETag != "" && tag == asset.gzETag) {
			return true
		}
	}
	return false
}

// acceptsGzip reports whether the request's Accept-Encoding allows gzip
// (explicitly, or via "*" when gzip is not listed) with a non-zero quality.
func acceptsGzip(r *http.Request) bool {
	gzipQ, starQ := -1.0, -1.0
	for _, value := range r.Header.Values("Accept-Encoding") {
		for value != "" {
			var part string
			part, value, _ = strings.Cut(value, ",")
			coding, params, _ := strings.Cut(part, ";")
			switch strings.ToLower(strings.TrimSpace(coding)) {
			case "gzip", "x-gzip":
				gzipQ = max(gzipQ, qValue(params))
			case "*":
				starQ = max(starQ, qValue(params))
			}
		}
	}
	if gzipQ >= 0 {
		return gzipQ > 0
	}
	return starQ > 0
}

// qValue parses the q parameter of one Accept-Encoding element (default 1).
func qValue(params string) float64 {
	for params != "" {
		var param string
		param, params, _ = strings.Cut(params, ";")
		key, value, ok := strings.Cut(strings.TrimSpace(param), "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(key), "q") {
			continue
		}
		q, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil || q < 0 {
			return 0
		}
		return q
	}
	return 1
}
