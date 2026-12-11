package web

import "embed"

// Assets holds the zero-build frontend served by GET /.
//
//go:embed index.html style.css app.js
var Assets embed.FS
