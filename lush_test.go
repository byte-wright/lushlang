package lush

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/akabio/expect"
)

func TestCompileOutsideRepo(t *testing.T) {
	dir := t.TempDir()

	err := os.Mkdir(filepath.Join(dir, "greet"), 0o700)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(filepath.Join(dir, "greet", "greet.lsh"), []byte(`
func hello(name string) string {
  return "hello " + name
}
`), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	// neither the main file's folder nor std may depend on the working directory
	t.Chdir(t.TempDir())

	for _, target := range []Target{Bash, Sh} {
		t.Run(string(target), func(t *testing.T) {
			script, err := Compile(`
import "strings"
import "./greet"

println(greet.hello("world"), strings.hasPrefix("world", "w"))
`, "main.lsh", dir, target)
			if err != nil {
				t.Fatal(err)
			}

			out, err := exec.Command(string(target), "-c", script).Output()
			if err != nil {
				t.Fatal(err)
			}

			expect.Value(t, "output", string(out)).ToBe("hello world true\n")
		})
	}
}
