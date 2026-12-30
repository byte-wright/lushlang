package test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/akabio/expect"
	"github.com/byte-wright/lush/internal/ast"
	"github.com/byte-wright/lush/internal/bash"
	"github.com/byte-wright/lush/internal/bcode"
	"github.com/byte-wright/lush/internal/c"
	"github.com/byte-wright/lush/internal/parser"
	"github.com/byte-wright/lush/internal/sh"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
	"gopkg.in/yaml.v2"
)

type TestSuite struct {
	Name  string  `yaml:"-"`
	Tests []*Test `yaml:"tests"`
}

type Test struct {
	Name        string   `yaml:"name"`
	Description string   `yaml:"description"`
	Only        bool     `yaml:"only"`
	Code        string   `yaml:"code"`
	Args        []string `yaml:"args"`
	Env         []string `yaml:"env"`
	Stdin       string   `yaml:"stdin"`
	Expected    string   `yaml:"expected"`
	Stderr      string   `yaml:"stderr"`
	Exit        int      `yaml:"exit"`
	Errors      []string `yaml:"errors"`
	// Targets limits the test to these backends, all without it
	Targets []string `yaml:"targets"`
}

var scripts = "scripts"

type target struct {
	name      string
	translate func(*bcode.Program) (string, []*ast.ASTError)
	// shells run the scripts on this machine, the ones that aren't installed are skipped
	shells [][]string
	images []string
	// shell runs the scripts in the containers
	shell string
	// builds are the flags of the C compiler for the programs that run instead of a script
	builds map[string][]string
}

var targets = []*target{
	// 3.2 is the oldest supported bash, macOS still ships it
	{name: "bash", translate: bash.Translate, shells: [][]string{{"bash"}}, images: []string{"bash:3.2", "bash:5.3"}, shell: "bash"},
	// alpine's sh is busybox, debian's is dash
	{name: "sh", translate: sh.Translate, shells: [][]string{{"dash"}, {"busybox", "sh"}}, images: []string{"alpine", "debian:stable-slim"}, shell: "sh"},
	// the sanitizers end a program that leaks or misuses memory with an error
	{name: "c", translate: c.Translate, builds: map[string][]string{
		"sanitized": {"-O0", "-g1", "-fsanitize=address,undefined", "-fno-sanitize-recover=all"},
		"optimized": {"-O2", "-Wall", "-Wno-unused-but-set-variable"},
	}},
}

var env = []string{"LUSH_TEST=hello", "lush_test=env"}

type runner func(t *testing.T, file, stdin string, args, env []string) (stdout, stderr string, exit int)

func TestAll(t *testing.T) {
	os.RemoveAll(scripts)

	files, err := os.ReadDir("./")
	if err != nil {
		t.Fatal(err)
	}
	suites := []*TestSuite{}

	for _, file := range files {
		name := file.Name()
		if strings.HasSuffix(name, ".yaml") {
			d, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			suite := &TestSuite{}
			err = yaml.UnmarshalStrict(d, &suite)
			if err != nil {
				t.Fatal(err)
			}
			suite.Name = name[:len(name)-5]
			suites = append(suites, suite)
		}
	}

	only := false
	for _, suite := range suites {
		for _, t := range suite.Tests {
			if t.Only {
				only = true
			}
		}
	}

	for _, tg := range targets {
		t.Run(tg.name, func(t *testing.T) {
			for _, shell := range tg.shells {
				t.Run("local-"+shell[0], func(t *testing.T) {
					_, err := exec.LookPath(shell[0])
					if err != nil {
						t.Skip(shell[0] + " isn't installed")
					}
					runSuites(t, tg, suites, only, runLocal(shell))
				})
			}

			for name, flags := range tg.builds {
				t.Run("local-"+name, func(t *testing.T) {
					_, err := exec.LookPath("cc")
					if err != nil {
						t.Skip("cc isn't installed")
					}
					if testing.Short() && name == "sanitized" {
						t.Skip("it takes most of the time")
					}
					runSuites(t, tg, suites, only, runNative(flags))
				})
			}

			for _, image := range tg.images {
				t.Run(image, func(t *testing.T) {
					testcontainers.SkipIfProviderIsNotHealthy(t)
					runSuites(t, tg, suites, only, startContainer(t, image, tg.shell))
				})
			}
		})
	}

	if only {
		t.Errorf("Test allways fails when only activated")
	}
}

func runSuites(t *testing.T, tg *target, suites []*TestSuite, only bool, run runner) {
	for _, suite := range suites {
		t.Run(suite.Name, func(t *testing.T) {
			folder := filepath.Join(scripts, tg.name, suite.Name)
			err := os.MkdirAll(folder, 0o700)
			if err != nil {
				t.Fatal(err)
			}

			for _, tc := range suite.Tests {
				if (!only || tc.Only) && (len(tc.Targets) == 0 || slices.Contains(tc.Targets, tg.name)) {
					t.Run(tc.Name, func(t *testing.T) {
						t.Parallel()

						defer func() {
							if t.Failed() && tc.Description != "" {
								t.Log(tc.Description)
							}
						}()

						prog, errors, err := parser.Parse(string(tc.Code), suite.Name+"/"+tc.Name+".lsh", "./std", os.DirFS("../std"))
						if err != nil {
							t.Fatal(err)
						}

						code := ""
						if len(errors) == 0 {
							err = os.WriteFile(filepath.Join(folder, asFile(tc.Name, "ast")), []byte(ast.Print(prog)), 0o600)
							if err != nil {
								t.Fatal(err)
							}

							bc, err := bcode.Compile(prog)
							if err != nil {
								t.Fatal(err)
							}

							err = os.WriteFile(filepath.Join(folder, asFile(tc.Name, "basm")), []byte(bcode.Print(bc)), 0o600)
							if err != nil {
								t.Fatal(err)
							}

							code, errors = tg.translate(bc)
						}

						expectedErrors := map[string]bool{}
						for _, e := range tc.Errors {
							expectedErrors[e] = true
						}

						for _, err := range errors {
							if !expectedErrors[err.Error()] {
								t.Errorf("unexpected error `%v`", err.Error())
							}
							delete(expectedErrors, err.Error())
						}

						for expe := range expectedErrors {
							t.Errorf("expected error `%v`", expe)
						}

						if len(errors) > 0 {
							return
						}

						ext := "sh"
						if tg.name == "c" {
							ext = "c"
						}
						file := filepath.Join(folder, asFile(tc.Name, ext))
						err = os.WriteFile(file, []byte(code), 0o700)
						if err != nil {
							t.Fatal(err)
						}

						stdin := ""
						if tc.Stdin != "" {
							stdin = filepath.Join(folder, asFile(tc.Name, "stdin"))
							err = os.WriteFile(stdin, []byte(tc.Stdin), 0o600)
							if err != nil {
								t.Fatal(err)
							}
						}

						stdout, stderr, exit := run(t, file, stdin, tc.Args, slices.Concat(env, tc.Env))

						expect.Value(t, "result", stdout).ToBe(tc.Expected)
						expect.Value(t, "stderr", stderr).ToBe(tc.Stderr)
						expect.Value(t, "exit code", exit).ToBe(tc.Exit)
					})
				}
			}
		})
	}
}

// command runs the script file, stdin is the path of its input. The exec of a container
// has no stdin, so the shell redirects it.
func command(shell []string, file, stdin string, args []string) []string {
	cmd := slices.Concat(shell, []string{file}, args)
	if stdin == "" {
		return cmd
	}

	if len(shell) == 0 {
		shell = []string{"sh"}
	}

	return slices.Concat(shell, []string{"-c", `in="$1"; shift; exec "$@" < "$in"`, "stdin", stdin}, cmd)
}

func runLocal(shell []string) runner {
	return func(t *testing.T, file, stdin string, args, env []string) (string, string, int) {
		return runShell(t, command(shell, file, stdin, args), env)
	}
}

// runNative builds the program of the C source file, a warning fails the test too
func runNative(flags []string) runner {
	return func(t *testing.T, file, stdin string, args, env []string) (string, string, int) {
		program := strings.TrimSuffix(file, ".c") + ".bin"
		out, err := exec.Command("cc", slices.Concat(flags, []string{"-o", program, file})...).CombinedOutput()
		if err != nil || len(out) > 0 {
			t.Fatal(err, string(out))
		}

		return runShell(t, command(nil, program, stdin, args), env)
	}
}

func runShell(t *testing.T, command, env []string) (string, string, int) {
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Env = append(os.Environ(), env...)

	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	err := cmd.Run()
	exit := 0
	if exitErr, isExitErr := err.(*exec.ExitError); isExitErr {
		exit = exitErr.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}

	return stdout.String(), stderr.String(), exit
}

func startContainer(t *testing.T, image, shell string) runner {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	ctr, err := testcontainers.Run(context.Background(), image,
		testcontainers.WithCmd("sleep", "infinity"),
		testcontainers.WithHostConfigModifier(func(hc *container.HostConfig) {
			// a mount instead of copies: the scripts are written while the tests run,
			// and some tests read files from the tests folder
			hc.Binds = []string{wd + ":/tests:ro"}
		}),
	)
	// sleep ignores SIGTERM as the container's first process, stopping would wait for 10s
	testcontainers.CleanupContainer(t, ctr, testcontainers.StopTimeout(0))
	if err != nil {
		t.Fatal(err)
	}

	return func(t *testing.T, file, stdin string, args, env []string) (string, string, int) {
		exit, output, err := ctr.Exec(context.Background(), command([]string{shell}, file, stdin, args),
			tcexec.WithWorkingDir("/tests"), tcexec.WithEnv(env))
		if err != nil {
			t.Fatal(err)
		}

		stdout := &bytes.Buffer{}
		stderr := &bytes.Buffer{}
		_, err = stdcopy.StdCopy(stdout, stderr, output)
		if err != nil {
			t.Fatal(err)
		}

		return stdout.String(), stderr.String(), exit
	}
}

var anum = regexp.MustCompile(`[^a-zA-Z0-9]`)

func asFile(s, ext string) string {
	return strings.ToLower(anum.ReplaceAllString(s, "_") + "." + ext)
}
