package executor

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

func TestGuestFileModesUnderPrivateWorkerUmask(t *testing.T) {
	if os.Getenv("HSOJ_TEST_PRIVATE_UMASK") != "1" {
		// umask is process-wide: exercise the deployment setting in a child so
		// concurrent fixture servers in the parent keep their own permissions.
		command := exec.Command(os.Args[0], "-test.run=^TestGuestFileModesUnderPrivateWorkerUmask$")
		command.Env = append(os.Environ(), "HSOJ_TEST_PRIVATE_UMASK=1")
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("private umask regression: %v\n%s", err, output)
		}
		return
	}
	syscall.Umask(0077)
	root := t.TempDir()
	source := filepath.Join(root, "source")
	if err := os.WriteFile(source, []byte("fixture source\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []os.FileMode{0644, 0600} {
		destination := filepath.Join(root, mode.String())
		if err := copyFile(source, destination, mode); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(destination)
		if err != nil || info.Mode().Perm() != mode {
			t.Fatalf("copied file does not preserve requested mode %v: %v", mode, err)
		}
	}
}
