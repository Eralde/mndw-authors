// Package static embeds the files served under /static/. The pages need no JavaScript.
package static

import "embed"

// FS holds the static files.
//
//go:embed style.css
var FS embed.FS
