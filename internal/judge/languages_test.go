package judge

import "testing"

func TestAdvertisedLanguageVersions(t *testing.T) {
	for language, versions := range map[string][]string{
		"cpp": {"11", "14", "17", "20", "23"}, "java": {"8", "11", "17", "21", "25"}, "python": {"3"}, "pascal": {"fpc"},
	} {
		for _, version := range versions {
			if !validLanguageVersion(language, version) {
				t.Errorf("catalog selection rejected: %s/%s", language, version)
			}
		}
	}
	for _, language := range []string{"cpp", "java", "python", "pascal", "go", "c"} {
		if validLanguageVersion(language, "../bin") {
			t.Errorf("invalid version accepted: %s", language)
		}
	}
}
