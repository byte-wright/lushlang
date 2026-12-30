package lush

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"

	"github.com/byte-wright/lush/internal/ast"
	"github.com/byte-wright/lush/internal/bash"
	"github.com/byte-wright/lush/internal/bcode"
	"github.com/byte-wright/lush/internal/c"
	"github.com/byte-wright/lush/internal/parser"
	"github.com/byte-wright/lush/internal/sh"
)

//go:embed std
var stdFiles embed.FS

// Target is what a script is compiled for.
type Target string

const (
	// Bash scripts need bash 3.2 or newer.
	Bash Target = "bash"
	// Sh scripts need a POSIX sh with local, like dash or busybox ash.
	Sh Target = "sh"
	// C is the source of a program for POSIX systems.
	C Target = "c"
	// Native is the program itself. Compile returns the same source as for C, the lush
	// command builds it with a C compiler.
	Native Target = "native"
)

// ParseTarget returns the target named name.
func ParseTarget(name string) (Target, error) {
	switch Target(name) {
	case Bash, Sh, C, Native:
		return Target(name), nil
	}

	return "", fmt.Errorf("unknown target %q, it's bash, sh, c or native", name)
}

// Compile compiles source to a script for target, see CompileDebug for name and dir.
func Compile(source, name, dir string, target Target) (string, error) {
	_, _, script, err := CompileDebug(source, name, dir, target)
	return script, err
}

// CompileDebug compiles source to a script for target, it also returns the printed AST and
// bcode. dir is the folder of source, imports starting with ./ or ../ start there, the
// others are from the built in std.
func CompileDebug(source, name, dir string, target Target) (string, string, string, error) {
	std, err := fs.Sub(stdFiles, "std")
	if err != nil {
		return "", "", "", err
	}

	prog, astErrs, err := parser.Parse(source, name, dir, std)
	if err != nil {
		return "", "", "", err
	}

	if len(astErrs) > 0 {
		return "", "", "", joinErrors(astErrs)
	}

	printed := ast.Print(prog)

	bc, err := bcode.Compile(prog)
	if err != nil {
		return "", "", "", err
	}

	bCode := bcode.Print(bc)

	translate := bash.Translate
	switch target {
	case Sh:
		translate = sh.Translate
	case C, Native:
		translate = c.Translate
	}

	script, astErrs := translate(bc)
	if len(astErrs) > 0 {
		return "", "", "", joinErrors(astErrs)
	}

	return printed, bCode, script, nil
}

func joinErrors(astErrs []*ast.ASTError) error {
	errs := []error{}
	for _, e := range astErrs {
		errs = append(errs, e)
	}

	return errors.Join(errs...)
}
