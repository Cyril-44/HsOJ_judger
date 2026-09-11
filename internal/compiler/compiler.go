package compiler

import "strings"

// Language is deployment-owned configuration. Source bytes and object paths
// from a job are never used as executable names or shell fragments.
type Language struct {
	Name        string
	Extension   string
	Compile     []string
	Run         []string
	Interpreted bool
}

var DefaultLanguages = map[string]Language{
	"go": {
		Name: "Go", Extension: ".go",
		Compile: []string{"/usr/local/bin/go", "build", "-trimpath", "-o", "{output}", "{source}"},
		Run:     []string{"{binary}"},
	},
	"cpp": {
		Name: "C++", Extension: ".cpp",
		Compile: []string{"/usr/bin/g++", "-std=c++17", "-O2", "-pipe", "-o", "{output}", "{source}"},
		Run:     []string{"{binary}"},
	},
	"c": {
		Name: "C", Extension: ".c",
		Compile: []string{"/usr/bin/gcc", "-std=c11", "-O2", "-pipe", "-o", "{output}", "{source}"},
		Run:     []string{"{binary}"},
	},
	"python": {
		Name: "Python", Extension: ".py",
		Run:         []string{"/usr/bin/python3", "{source}"},
		Interpreted: true,
	},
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
