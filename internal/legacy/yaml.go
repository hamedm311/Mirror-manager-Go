package legacy

import (
	"fmt"
	"io"

	"gopkg.in/yaml.v3"
)

// encodeYAML writes v as YAML with 2-space indentation.
func encodeYAML(w io.Writer, v any) error {
	enc := yaml.NewEncoder(w)
	enc.SetIndent(2)
	if err := enc.Encode(v); err != nil {
		return fmt.Errorf("encode yaml: %w", err)
	}
	return enc.Close()
}

// EncodeYAML writes v (a MirrorsFile, OnDemandFile, …) as YAML.
func EncodeYAML(w io.Writer, v any) error { return encodeYAML(w, v) }
