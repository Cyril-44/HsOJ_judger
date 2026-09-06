// Package languages contains the declarative language configuration types used
// by deployments that load configs/languages.json.
package languages

import (
	"encoding/json"
	"io"
)

type Definition struct {
	Name             string   `json:"name"`
	SourceExtensions []string `json:"source_extensions"`
	Compile          []string `json:"compile,omitempty"`
	Run              []string `json:"run"`
}

func Load(r io.Reader) (map[string]Definition, error) {
	var definitions map[string]Definition
	err := json.NewDecoder(r).Decode(&definitions)
	return definitions, err
}
