// Package web embeds the browser assets so the server can run from any directory.
package web

import "embed"

// Assets contains the event page and its self-hosted JavaScript and CSS.
//
//go:embed templates/*.html static/*
var Assets embed.FS
