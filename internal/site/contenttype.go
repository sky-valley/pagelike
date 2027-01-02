package site

import (
	"mime"
	"path"
	"strings"
)

// extTypes is pagelike's extension table for content-type inference
// (docs/spec/reading-writing.md R-RW-60); it is consulted before the
// platform's MIME table so results do not depend on the host OS.
var extTypes = map[string]string{
	".css": "text/css", ".js": "text/javascript", ".mjs": "text/javascript", ".json": "application/json",
	".xml": "application/xml", ".rss": "application/rss+xml", ".atom": "application/atom+xml",
	".svg": "image/svg+xml", ".xhtml": "application/xhtml+xml", ".png": "image/png", ".jpg": "image/jpeg",
	".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp", ".avif": "image/avif",
	".ico": "image/x-icon", ".woff": "font/woff", ".woff2": "font/woff2", ".ttf": "font/ttf", ".otf": "font/otf",
	".pdf": "application/pdf", ".txt": "text/plain", ".csv": "text/csv", ".md": "text/markdown",
	".zip": "application/zip", ".wasm": "application/wasm", ".mp3": "audio/mpeg", ".mp4": "video/mp4",
	".webm": "video/webm",
}

// ResolveContentType applies PageLove's upload rule order: .html/.htm is
// always text/html; else the explicit header, verbatim; else the
// extension; else application/octet-stream.
func ResolveContentType(p, header string) string {
	ext := strings.ToLower(path.Ext(p))
	if ext == ".html" || ext == ".htm" {
		return "text/html"
	}
	if h := strings.TrimSpace(header); h != "" {
		return h
	}
	if t, ok := extTypes[ext]; ok {
		return t
	}
	if ext != "" {
		if t := mime.TypeByExtension(ext); t != "" {
			return t
		}
	}
	return "application/octet-stream"
}
