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
	"syscall"

	"github.com/byte-wright/lush"
)

const usage = `usage:
  lush build [-o file] [-target sh] main.lsh   compiles main.lsh to bash, without -o to stdout
  lush run [-target sh] main.lsh [args...]     compiles main.lsh and runs it with bash

  -target bash or sh, sh is a POSIX sh like dash or busybox ash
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

	sh, err := compile(flags.Arg(0), target)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}

	if *out == "" {
		_, err = fmt.Fprint(stdout, sh)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}

		return 0
	}

	err = writeExecutable(*out, sh)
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

	sh, err := compile(flags.Arg(0), target)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}

	// sh -c would need no file, but Linux limits a single argument to 128 KiB
	f, err := os.CreateTemp("", "lush-*.sh")
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer os.Remove(f.Name())

	_, err = f.WriteString(sh)
	if err != nil {
		f.Close()
		fmt.Fprintln(stderr, err)
		return 1
	}

	err = f.Close()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}

	cmd := exec.Command(string(target), append([]string{f.Name()}, flags.Args()[1:]...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr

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

	sh, err := lush.Compile(string(src), path, filepath.Dir(path), target)
	if err != nil {
		return "", err
	}

	return sh + "\n", nil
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
