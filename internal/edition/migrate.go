package edition

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// migrations[v] upgrades a document from schemaVersion v to v+1. Version 0 is a draft without schemaVersion.
var migrations = map[int]func(m map[string]any) error{
	0: func(m map[string]any) error { return nil },
}

// Migrate upgrades raw to CurrentSchemaVersion and validates the result. changed is false when raw was current.
func Migrate(raw []byte) (out []byte, from int, changed bool, err error) {
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return nil, 0, false, fmt.Errorf("edition.json: %w", err)
	}
	if v, ok := m["schemaVersion"]; ok {
		n, ok := v.(json.Number)
		i, err := n.Int64()
		if !ok || err != nil || i < 0 {
			return nil, 0, false, fmt.Errorf("edition.json: schemaVersion must be a non-negative integer")
		}
		from = int(i)
	}
	if from > CurrentSchemaVersion {
		return nil, from, false, fmt.Errorf("edition.json has schemaVersion %d, this control-plane knows %d: update control-plane", from, CurrentSchemaVersion)
	}
	for v := from; v < CurrentSchemaVersion; v++ {
		if err := migrations[v](m); err != nil {
			return nil, from, false, err
		}
		m["schemaVersion"] = v + 1
	}
	renamed := false
	if m["channel"] == "canary" { // the old name of edge
		m["channel"], renamed = "edge", true
	}
	out, err = json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, from, false, err
	}
	out = append(out, '\n')
	if _, err := Parse(out); err != nil {
		return nil, from, false, err
	}
	return out, from, from != CurrentSchemaVersion || renamed, nil
}
