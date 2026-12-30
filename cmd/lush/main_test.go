package main

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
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

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errors.New("no space left")
}

func TestBuildToFailingStdout(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "main.lsh"), `println("hi")`)

	stderr := &bytes.Buffer{}
	code := run([]string{"build", filepath.Join(dir, "main.lsh")}, strings.NewReader(""), failingWriter{}, stderr)
	expect.Value(t, "stderr", stderr.String()).ToBe("no space left\n")
	expect.Value(t, "exit code", code).ToBe(1)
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

// The signals go to the test itself, without lush handling them they end it.
func TestRunSignals(t *testing.T) {
	for _, tc := range []struct {
		name    string
		target  string
		signal  syscall.Signal
		ignored bool
		// seconds is how long the script's command runs when no signal ends it
		seconds string
		exit    int
	}{
		{"hangup bash", "bash", syscall.SIGHUP, false, "5", 129},
		{"hangup sh", "sh", syscall.SIGHUP, false, "5", 129},
		{"terminate bash", "bash", syscall.SIGTERM, false, "5", 143},
		{"terminate sh", "sh", syscall.SIGTERM, false, "5", 143},
		// bash ignores it, so the script goes on
		{"quit bash", "bash", syscall.SIGQUIT, false, "0.2", 0},
		{"hangup native", "native", syscall.SIGHUP, false, "5", 129},
		{"terminate native", "native", syscall.SIGTERM, false, "5", 143},
		{"quit native", "native", syscall.SIGQUIT, false, "5", 131},
		{"ignored hangup native", "native", syscall.SIGHUP, true, "0.2", 0},
		// like with nohup
		{"ignored hangup bash", "bash", syscall.SIGHUP, true, "0.2", 0},
		{"ignored hangup sh", "sh", syscall.SIGHUP, true, "0.2", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			main := filepath.Join(t.TempDir(), "main.lsh")
			// the pipe makes the script use temp files
			writeFile(t, main, `
for line in try cmd("sh", "-c", "echo started; exec sleep `+tc.seconds+`", stdout: pipe) {
  println(line)
}
`)

			if tc.ignored {
				signal.Ignore(tc.signal)
				defer func() {
					// signal.Ignored stays true after a Reset, only Notify clears it
					signal.Notify(make(chan os.Signal, 1), tc.signal)
					signal.Reset(tc.signal)
				}()
			}

			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)

			stdout, scriptOut := io.Pipe()
			exit := make(chan int)
			go func() {
				exit <- run([]string{"run", "-target", tc.target, main}, strings.NewReader(""), scriptOut, io.Discard)
			}()

			line, err := bufio.NewReader(stdout).ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			expect.Value(t, "stdout", line).ToBe("started\n")

			err = syscall.Kill(os.Getpid(), tc.signal)
			if err != nil {
				t.Fatal(err)
			}

			expect.Value(t, "exit code", <-exit).ToBe(tc.exit)

			left, err := os.ReadDir(tmp)
			if err != nil {
				t.Fatal(err)
			}
			expect.Value(t, "files left", len(left)).ToBe(0)
		})
	}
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
	expect.Value(t, "stderr", stderr).ToBe("unknown target \"zsh\", it's bash, sh, c or native\n")
	expect.Value(t, "exit code", code).ToBe(2)
}

func TestTargetC(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFile(t, "main.lsh", `println("hi", args())`)

	source, stderr, code := runLush("", "build", "-target", "c", "main.lsh")
	expect.Value(t, "stderr", stderr).ToBe("")
	expect.Value(t, "exit code", code).ToBe(0)
	expect.Value(t, "source", source).ToContain("int main(")

	stdout, stderr, code := runLush("", "build", "-target", "c", "-o", "main.c", "main.lsh")
	expect.Value(t, "stdout", stdout).ToBe("")
	expect.Value(t, "stderr", stderr).ToBe("")
	expect.Value(t, "exit code", code).ToBe(0)

	file, err := os.ReadFile("main.c")
	if err != nil {
		t.Fatal(err)
	}
	expect.Value(t, "file", string(file)).ToBe(source)

	stdout, stderr, code = runLush("", "run", "-target", "c", "main.lsh", "a")
	expect.Value(t, "stdout", stdout).ToBe("hi [a]\n")
	expect.Value(t, "stderr", stderr).ToBe("")
	expect.Value(t, "exit code", code).ToBe(0)
}

func TestTargetNative(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFile(t, "main.lsh", `import "strings"

println(strings.toUpper(args()[0]), len("héllo"))
try cmd("cat")
println(1 / (len(args()) - 1))
`)

	stdout, stderr, code := runLush("", "build", "-target", "native", "-o", "main", "main.lsh")
	expect.Value(t, "stdout", stdout).ToBe("")
	expect.Value(t, "stderr", stderr).ToBe("")
	expect.Value(t, "exit code", code).ToBe(0)

	out, err := exec.Command("./main", "abc", "d").Output()
	if err != nil {
		t.Fatal(err)
	}
	expect.Value(t, "output", string(out)).ToBe("ABC 5\n1\n")

	stdout, stderr, code = runLush("from stdin\n", "run", "-target", "native", "main.lsh", "abc")
	expect.Value(t, "stdout", stdout).ToBe("ABC 5\nfrom stdin\n")
	expect.Value(t, "stderr", stderr).ToBe("main.lsh:5:9: division by zero\n")
	expect.Value(t, "exit code", code).ToBe(2)
}

func TestTargetNativeErrors(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFile(t, "main.lsh", `println("hi")`)

	_, stderr, code := runLush("", "build", "-target", "native", "main.lsh")
	expect.Value(t, "stderr", stderr).ToBe("-target native needs the file of the program, -o file\n")
	expect.Value(t, "exit code", code).ToBe(2)

	t.Setenv("CC", "no-such-compiler -x")
	_, stderr, code = runLush("", "build", "-target", "native", "-o", "main", "main.lsh")
	expect.Value(t, "stderr", stderr).ToContain("a native program needs a C compiler, $CC can name another one")
	expect.Value(t, "exit code", code).ToBe(1)

	t.Setenv("CC", "false")
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	_, stderr, code = runLush("", "run", "-target", "native", "main.lsh")
	expect.Value(t, "stderr", stderr).ToBe("false: exit status 1\n")
	expect.Value(t, "exit code", code).ToBe(1)

	left, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	expect.Value(t, "files left", len(left)).ToBe(0)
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
