package web

import "embed"

// Assets holds the zero-build frontend served by GET /.
//
//go:embed index.html style.css js/*.js fonts/* manifest.webmanifest sw.js icon.svg icon-192.png icon-512.png
var Assets embed.FS
