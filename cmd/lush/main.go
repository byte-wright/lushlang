package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/byte-wright/lush"
)

const usage = `usage:
  lush build [-o file] [-target name] main.lsh   compiles main.lsh, without -o to stdout
  lush run [-target name] main.lsh [args...]     compiles main.lsh and runs it

  -target bash     a bash script, the default
          sh       a script for a POSIX sh like dash or busybox ash
          c        C source, run builds it like native
          native   a program, needs -o. It's built with $CC and $CFLAGS, by default cc -O2
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}

	switch args[0] {
	case "build":
		return build(args[1:], stdout, stderr)
	case "run":
		return runScript(args[1:], stdin, stdout, stderr)
	case "help", "-h", "-help", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	}

	fmt.Fprintf(stderr, "unknown command %q\n%v", args[0], usage)
	return 2
}

func build(args []string, stdout, stderr io.Writer) int {
	flags := newFlags("build", stderr)
	out := flags.String("o", "", "")
	targetName := flags.String("target", "bash", "")

	err := flags.Parse(args)
	if err != nil {
		return parseExit(err)
	}

	if flags.NArg() != 1 {
		fmt.Fprint(stderr, usage)
		return 2
	}

	target, err := lush.ParseTarget(*targetName)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}

	if target == lush.Native && *out == "" {
		fmt.Fprintln(stderr, "-target native needs the file of the program, -o file")
		return 2
	}

	code, err := compile(flags.Arg(0), target)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}

	if *out == "" {
		_, err = fmt.Fprint(stdout, code)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}

		return 0
	}

	switch target {
	case lush.Native:
		err = buildNative(*out, code, stderr)
	case lush.C:
		err = os.WriteFile(*out, []byte(code), 0o644)
	default:
		err = writeExecutable(*out, code)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}

	return 0
}

// runScript returns the exit code of the script, so it can't tell a compile error from a
// script that fails, both exit with 1 and write the message to stderr
func runScript(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	flags := newFlags("run", stderr)
	targetName := flags.String("target", "bash", "")

	// the flags end at the file, the ones after it are the script's
	err := flags.Parse(args)
	if err != nil {
		return parseExit(err)
	}

	if flags.NArg() == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}

	target, err := lush.ParseTarget(*targetName)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}

	code, err := compile(flags.Arg(0), target)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}

	sigs := make(chan os.Signal, 1)
	for _, s := range []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT} {
		// Notify turns an ignored signal on again, also for the shell, so nohup would do nothing
		if !signal.Ignored(s) {
			signal.Notify(sigs, s)
		}
	}
	defer func() {
		signal.Stop(sigs)
		close(sigs)
	}()

	// after the signals, or one could leave the file behind while the C compiler runs. sh -c
	// would need no file, but Linux limits a single argument to 128 KiB.
	command, err := writeRunnable(code, target, stderr)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer os.Remove(command[len(command)-1])

	command = append(command, flags.Args()[1:]...)
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr

	err = cmd.Start()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}

	go func() {
		for s := range sigs {
			// the terminal sends Ctrl-C to the shell too, lush waits for its exit code and removes
			// the file. The others can be for lush alone, without passing them on the shell
			// would go on alone.
			if s != os.Interrupt {
				cmd.Process.Signal(s)
			}
		}
	}()

	err = cmd.Wait()

	exitErr := &exec.ExitError{}
	if errors.As(err, &exitErr) {
		status, ok := exitErr.Sys().(syscall.WaitStatus)
		if ok && status.Signaled() {
			return 128 + int(status.Signal())
		}
		return exitErr.ExitCode()
	}

	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}

	return 0
}

func newFlags(name string, stderr io.Writer) *flag.FlagSet {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprint(stderr, usage) }
	return flags
}

func parseExit(err error) int {
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	return 2
}

func compile(path string, target lush.Target) (string, error) {
	src, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}

	code, err := lush.Compile(string(src), path, filepath.Dir(path), target)
	if err != nil {
		return "", err
	}

	return code + "\n", nil
}

// buildNative builds the program at path from its C source
func buildNative(path, code string, stderr io.Writer) error {
	cc := fieldsOf("CC", "cc")

	args := append(cc[1:], fieldsOf("CFLAGS", "-O2")...)
	cmd := exec.Command(cc[0], append(args, "-o", path, "-x", "c", "-")...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(code), stderr, stderr

	err := cmd.Run()
	if errors.Is(err, exec.ErrNotFound) {
		return fmt.Errorf("%w, a native program needs a C compiler, $CC can name another one", err)
	}
	if err != nil {
		return fmt.Errorf("%v: %w", cc[0], err)
	}

	return nil
}

// fieldsOf splits an env var into words like make does, so CC can be "zig cc -target ..."
func fieldsOf(env, fallback string) []string {
	fields := strings.Fields(os.Getenv(env))
	if len(fields) == 0 {
		return []string{fallback}
	}
	return fields
}

// writeRunnable writes the script or the program into a temp file and returns the command
// that runs it, the file is its last word
func writeRunnable(code string, target lush.Target, stderr io.Writer) ([]string, error) {
	f, err := os.CreateTemp("", "lush-*")
	if err != nil {
		return nil, err
	}

	command := []string{string(target), f.Name()}
	if target == lush.C || target == lush.Native {
		command = []string{f.Name()}
		err = errors.Join(f.Close(), buildNative(f.Name(), code, stderr))
	} else {
		_, err = f.WriteString(code)
		err = errors.Join(err, f.Close())
	}

	if err != nil {
		os.Remove(f.Name())
		return nil, err
	}

	return command, nil
}

func writeExecutable(path, sh string) error {
	err := os.WriteFile(path, []byte(sh), 0o755)
	if err != nil {
		return err
	}

	info, err := os.Stat(path)
	if err != nil {
		return err
	}

	// WriteFile keeps the mode of an existing file, like one from an earlier build to stdout.
	// It gets executable where it's readable.
	mode := info.Mode().Perm()
	return os.Chmod(path, mode|(mode&0o444)>>2)
}
