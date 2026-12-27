// Package templates embeds the server-rendered pages. Pages are html/template files; the text in them comes from
// the i18n catalog, never from author content.
package templates

import "embed"

// FS holds the page templates.
//
//go:embed *.html
var FS embed.FS
