package web

import "embed"

// Assets holds the zero-build frontend served by GET /.
//
//go:embed index.html style.css js/*.js fonts/*
var Assets embed.FS
