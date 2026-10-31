package compiler

import (
	"fmt"
	"strings"

	"github.com/cyril/HsOJ_judger/configs/languages"
)

// Language is deployment-owned configuration. Job content never supplies an
// executable, a source filename, or a shell command.
type Language struct {
	Name           string
	Extension      string
	SourceName     string
	Compile        []string
	Package        []string
	Run            []string
	Versions       []string
	DefaultVersion string
	Interpreted    bool
}

func FromDefinition(def languages.Definition) Language {
	extension := ""
	if len(def.SourceExtensions) > 0 {
		extension = def.SourceExtensions[0]
	}
	return Language{Name: def.Name, Extension: extension, SourceName: def.SourceName,
		Compile: def.Compile, Package: def.Package, Run: def.Run,
		Versions: def.Versions, DefaultVersion: def.DefaultVersion,
		Interpreted: len(def.Compile) == 0}
}

var DefaultLanguages = func() map[string]Language {
	result := make(map[string]Language)
	for name, def := range languages.Defaults() {
		result[name] = FromDefinition(def)
	}
	return result
}()

// ForVersion only interpolates deployment-approved version strings. A job can
// never turn a version into an arbitrary tool path or command argument.
func (def Language) ForVersion(version string) (Language, error) {
	if len(def.Versions) == 0 {
		return def, nil
	}
	if version == "" {
		version = def.DefaultVersion
	}
	allowed := false
	for _, candidate := range def.Versions {
		if candidate == version && candidate != "" && !strings.ContainsAny(candidate, "/\\{}\x00") {
			allowed = true
			break
		}
	}
	if !allowed {
		return Language{}, fmt.Errorf("unsupported %s language version %q", def.Name, version)
	}
	values := map[string]string{"version": version}
	def.Compile = substitute(def.Compile, values)
	def.Package = substitute(def.Package, values)
	def.Run = substitute(def.Run, values)
	return def, nil
}

func substitute(in []string, values map[string]string) []string {
	out := make([]string, len(in))
	for i, arg := range in {
		for key, value := range values {
			arg = strings.ReplaceAll(arg, "{"+key+"}", value)
		}
		out[i] = arg
	}
	return out
}
