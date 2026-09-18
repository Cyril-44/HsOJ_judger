package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadEnv(t *testing.T) {
	const loaded = "HSOJ_TEST_DOTENV_LOADED"
	const existing = "HSOJ_TEST_DOTENV_EXISTING"
	const empty = "HSOJ_TEST_DOTENV_EMPTY"
	t.Setenv(loaded, "")
	if err := os.Unsetenv(loaded); err != nil {
		t.Fatal(err)
	}
	t.Setenv(existing, "from-process")
	t.Setenv(empty, "")
	path := filepath.Join(t.TempDir(), ".env")
	data := "# configuration\n" + loaded + "='value with spaces # literal'\n" +
		existing + "=from-file\n" + empty + "=from-file\n"
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if err := loadEnv(path); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		loaded: "value with spaces # literal", existing: "from-process", empty: "",
	} {
		if got := os.Getenv(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}

func TestLoadEnvMissing(t *testing.T) {
	if err := loadEnv(filepath.Join(t.TempDir(), ".env")); err != nil {
		t.Fatal(err)
	}
}

func TestLoadEnvInvalid(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("HSOJ_TEST_DOTENV_INVALID='unterminated\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := loadEnv(path); err == nil {
		t.Fatal("expected an error for invalid dotenv syntax")
	}
}

func TestLoadEnvUnreadable(t *testing.T) {
	if err := loadEnv(t.TempDir()); err == nil {
		t.Fatal("expected an error when the dotenv path is a directory")
	}
}
