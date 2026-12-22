// Package entitydoc embeds the canonical Entity v3 schema for buildytech/control-plane.
package entitydoc

import _ "embed"

// ControlPlaneJSON is the embedded Entity v3 model (urn:smarty-cab:entity:3).
//
//go:embed control-plane.entity.json
var ControlPlaneJSON []byte
