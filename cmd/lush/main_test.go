package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/akabio/expect"
)

func runLush(stdin string, args ...string) (string, string, int) {
	stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
	code := run(args, strings.NewReader(stdin), stdout, stderr)
	return stdout.String(), stderr.String(), code
}

func writeFile(t *testing.T, path, content string) {
	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func TestBuildToStdout(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "main.lsh"), `println("hi", [1, 2])`)

	sh, stderr, code := runLush("", "build", filepath.Join(dir, "main.lsh"))
	expect.Value(t, "stderr", stderr).ToBe("")
	expect.Value(t, "exit code", code).ToBe(0)
	expect.Value(t, "script", sh).ToHavePrefix("#!/usr/bin/env bash\n")
	expect.Value(t, "script", sh).ToHaveSuffix("\n")

	out, err := exec.Command("bash", "-c", sh).Output()
	if err != nil {
		t.Fatal(err)
	}
	expect.Value(t, "output", string(out)).ToBe("hi [1 2]\n")
}

func TestBuildToFile(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "main.lsh"), `println("hi")`)
	out := filepath.Join(dir, "main.sh")
	writeFile(t, out, "old")

	err := os.Chmod(out, 0o640)
	if err != nil {
		t.Fatal(err)
	}

	stdout, stderr, code := runLush("", "build", "-o", out, filepath.Join(dir, "main.lsh"))
	expect.Value(t, "stdout", stdout).ToBe("")
	expect.Value(t, "stderr", stderr).ToBe("")
	expect.Value(t, "exit code", code).ToBe(0)

	info, err := os.Stat(out)
	if err != nil {
		t.Fatal(err)
	}
	expect.Value(t, "mode", info.Mode().Perm()).ToBe(os.FileMode(0o750))

	result, err := exec.Command(out).Output()
	if err != nil {
		t.Fatal(err)
	}
	expect.Value(t, "output", string(result)).ToBe("hi\n")
}

func TestBuildError(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFile(t, "app/main.lsh", "x = 1\nprintln(y)\n")

	stdout, stderr, code := runLush("", "build", "-o", "main.sh", "app/main.lsh")
	expect.Value(t, "stdout", stdout).ToBe("")
	expect.Value(t, "stderr", stderr).ToBe("app/main.lsh:2:9: variable 'y' is not defined\n")
	expect.Value(t, "exit code", code).ToBe(1)

	_, err := os.Stat("main.sh")
	expect.Value(t, "no file", os.IsNotExist(err)).ToBe(true)
}

func TestRun(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFile(t, "app/greet/greet.lsh", `
func hello(name string) string {
  return "hello " + name
}
`)
	writeFile(t, "app/main.lsh", `import "./greet"

println(greet.hello(args()[0]), args())
try cmd("cat")
a = [1]
println(a[5])
`)

	stdout, stderr, code := runLush("from stdin\n", "run", "app/main.lsh", "world", "-x")
	expect.Value(t, "stdout", stdout).ToBe("hello world [world -x]\nfrom stdin\n")
	expect.Value(t, "stderr", stderr).ToBe("app/main.lsh:6:9: index out of range [5] with length 1\n")
	expect.Value(t, "exit code", code).ToBe(2)
}

func TestRunError(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "main.lsh"), `try cmd("false")`)

	stdout, stderr, code := runLush("", "run", filepath.Join(dir, "main.lsh"))
	expect.Value(t, "stdout", stdout).ToBe("")
	expect.Value(t, "stderr", stderr).ToBe("false failed with exit code 1\n")
	expect.Value(t, "exit code", code).ToBe(1)
}

func TestTargetSh(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFile(t, "main.lsh", `import "strings"

println(strings.toUpper(args()[0]), len("héllo"), [1, 2])
`)

	sh, stderr, code := runLush("", "build", "-target", "sh", "main.lsh")
	expect.Value(t, "stderr", stderr).ToBe("")
	expect.Value(t, "exit code", code).ToBe(0)
	expect.Value(t, "script", sh).ToHavePrefix("#!/bin/sh\n")

	stdout, stderr, code := runLush("", "run", "-target", "sh", "main.lsh", "abc")
	expect.Value(t, "stdout", stdout).ToBe("ABC 5 [1 2]\n")
	expect.Value(t, "stderr", stderr).ToBe("")
	expect.Value(t, "exit code", code).ToBe(0)

	_, stderr, code = runLush("", "build", "-target", "zsh", "main.lsh")
	expect.Value(t, "stderr", stderr).ToBe("unknown target \"zsh\", it's bash or sh\n")
	expect.Value(t, "exit code", code).ToBe(2)
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{{}, {"compile"}, {"build"}, {"build", "a.lsh", "b.lsh"}, {"build", "-x", "a.lsh"}, {"run"}} {
		stdout, stderr, code := runLush("", args...)
		expect.Value(t, "stdout", stdout).ToBe("")
		expect.Value(t, "stderr", stderr).ToContain(usage)
		expect.Value(t, "exit code", code).ToBe(2)
	}

	stdout, _, code := runLush("", "help")
	expect.Value(t, "stdout", stdout).ToBe(usage)
	expect.Value(t, "exit code", code).ToBe(0)
}
