// Package schemas holds the published JSON Schemas of edition.json and license.json (ADR 0004). This directory is the
// one source: the configurator vendors a pinned copy, and the Go code embeds these exact bytes.
package schemas

import _ "embed"

//go:embed edition.schema.json
var Edition []byte

//go:embed license.schema.json
var License []byte
