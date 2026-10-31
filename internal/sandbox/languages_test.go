package sandbox

import (
	"reflect"
	"testing"
)

func TestCompilerJoinedOutputPathIsMappedIntoWorkspace(t *testing.T) {
	_, args, err := isolateProgram(Command{Program: "/usr/bin/fpc", Args: []string{"-o/private/build/executable", "/private/build/source.pas"}}, nil, "/private/build")
	if err != nil || !reflect.DeepEqual(args, []string{"-o/oj/executable", "/oj/source.pas"}) {
		t.Fatalf("compiler path escaped workspace mapping: %v %v", args, err)
	}
}

func TestOnlyKnownJDKExecutablesReceivePublicConfiguration(t *testing.T) {
	for _, program := range []string{"/usr/bin/java", "/oj/java", "/usr/lib/jvm/java-17-openjdk-amd64/bin/../../bin/java", "/usr/bin/g++"} {
		if got := javaConfigurationDirs(program); len(got) != 0 {
			t.Fatalf("unexpected configuration for %s: %v", program, got)
		}
	}
	if got := javaConfigurationDirs("/usr/lib/jvm/java-17-openjdk-amd64/bin/java"); !reflect.DeepEqual(got, []string{"/etc/java-17-openjdk"}) {
		t.Fatalf("JDK configuration: %v", got)
	}
}
