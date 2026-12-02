// Package web holds the admin panel's static files (CSS, JS, fonts), embedded
// into the mirrord binary.
package web

import "embed"

// Static is the web/static tree; paths inside it start with "static/".
//
//go:embed static
var Static embed.FS
