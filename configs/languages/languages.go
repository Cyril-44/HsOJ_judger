// Package languages contains the declarative language configuration types used
// by deployments that load configs/languages.json.
package languages

import (
	_ "embed"
	"encoding/json"
	"io"
	"strings"
)

type Definition struct {
	Name             string   `json:"name"`
	SourceExtensions []string `json:"source_extensions"`
	Compile          []string `json:"compile,omitempty"`
	Package          []string `json:"package,omitempty"`
	SourceName       string   `json:"source_name,omitempty"`
	Versions         []string `json:"versions,omitempty"`
	DefaultVersion   string   `json:"default_version,omitempty"`
	Run              []string `json:"run"`
}

//go:embed languages.json
var defaults string

func Defaults() map[string]Definition {
	definitions, err := Load(strings.NewReader(defaults))
	if err != nil {
		panic(err)
	}
	return definitions
}

func Load(r io.Reader) (map[string]Definition, error) {
	var definitions map[string]Definition
	err := json.NewDecoder(r).Decode(&definitions)
	return definitions, err
}
