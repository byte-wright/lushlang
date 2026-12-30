// Package sh translates bcode to POSIX sh with local, like dash and busybox ash.
//
// sh has no arrays. An array X is the variable N_X with its length and one variable per
// element, E0_X, E1_X and so on, read and written with eval. User names start with a
// lowercase letter, so none of these can be one of them.
package sh

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/byte-wright/lush/internal/ast"
	"github.com/byte-wright/lush/internal/bcode"
	"github.com/byte-wright/lush/internal/common"
)

type sh struct {
	p         *bcode.Program
	lines     []string
	indent    int
	usedFuncs map[string]bool
	// canFail is set while translating a function that can fail, and main
	canFail bool
	// active are the cmds whose bodies are around the current command, loops is the
	// number of loops around it, both in the current function
	active []*activeCmd
	loops  int
	// defined are the full names of the functions that have an sh definition
	defined map[string]bool
	// scalars and arrays are the locals of the current function. They are declared once at
	// its start: dash adds an entry for every local that runs, so one in a loop would grow
	// with each iteration.
	scalars []string
	arrays  []string
	locals  map[string]bool
	// pipes are the fds of the pipes that bodies of the current function read
	pipes    map[string]int
	usesArgs bool
	usesNl   bool
	errors   []*ast.ASTError
}

// Translate returns the errors of calls to external functions that have no sh code.
func Translate(p *bcode.Program) (string, []*ast.ASTError) {
	b := &sh{
		p:         p,
		usedFuncs: map[string]bool{},
		defined:   map[string]bool{},
	}

	b.translate()

	if len(b.errors) > 0 {
		return "", b.errors
	}

	return strings.Join(b.lines, "\n"), nil
}

func (b *sh) translate() {
	b.print("#!/bin/sh")

	reachable := bcode.Reachable(b.p)

	defs := []*bcode.FuncDef{}
	for _, fd := range b.p.Funcs {
		if fd.Target == "" || fd.Target == "sh" {
			b.defined[fd.FullName()] = true
			if reachable[fd.FullName()] {
				defs = append(defs, fd)
			}
		}
	}

	for _, fd := range defs {
		b.function("lsh_"+fd.FullName(), fd.Body, fd.CanFail)
	}

	// main fails like a function, the last line ends the script with its error
	b.function("main", b.p.Main, true)

	if b.usesArgs {
		b.useFunc("arrayCode")
	}

	ufncs := []string{}
	for fn := range b.usedFuncs {
		ufncs = append(ufncs, fn)
	}

	sort.Strings(ufncs)

	for _, fn := range ufncs {
		iFunc, isInternal := funcs[fn]
		if !isInternal {
			panic("func not found " + fn)
		}

		b.print("")
		b.print("lsh__" + fn + "() {")
		b.print(iFunc.code)
		b.print("}")
	}

	b.print("")

	if b.usesNl {
		b.print("L_nl='\n'")
	}

	if b.usesArgs {
		b.print(`lsh__arrayCode L_args $# "" "" 1`)
		b.print(`eval "$L_w"`)
	}

	// before main, a script stops before it does anything when it can't run
	if b.usedFuncs["u8init"] {
		b.print("lsh__u8init")
	}

	b.print(`main || { printf '%s\n' "$L_err" >&2; exit 1; }`)
}

// function translates a function, its locals are declared at its start
func (b *sh) function(name string, body *bcode.Block, canFail bool) {
	b.print(name + "() {")
	start := len(b.lines)

	b.scalars, b.arrays = nil, nil
	b.locals = map[string]bool{}
	b.pipes = map[string]int{}
	b.canFail = canFail
	b.body(body)

	decls := []string{}
	prefix := strings.Repeat("  ", b.indent+1)
	for _, names := range chunks(b.scalars, 8) {
		decls = append(decls, prefix+"local "+strings.Join(names, " "))
	}

	// the capacity is the number of elements that are locals of this function already
	arrays := []string{}
	for _, a := range b.arrays {
		arrays = append(arrays, "N_"+a, "C_"+a+"=0")
	}
	for _, names := range chunks(arrays, 8) {
		decls = append(decls, prefix+"local "+strings.Join(names, " "))
	}

	b.lines = append(b.lines[:start], append(decls, b.lines[start:]...)...)
	b.print("}")
}

func chunks(names []string, size int) [][]string {
	out := [][]string{}
	for len(names) > 0 {
		n := min(size, len(names))
		out = append(out, names[:n])
		names = names[n:]
	}
	return out
}

// local makes name a local of the current function
func (b *sh) local(name string) {
	if b.locals[name] {
		return
	}
	b.locals[name] = true
	b.scalars = append(b.scalars, name)
}

func (b *sh) localArray(name string) {
	if b.locals["N_"+name] {
		return
	}
	b.locals["N_"+name] = true
	b.arrays = append(b.arrays, name)
}

// body translates the block of a function. A function that can fail returns 1 when it
// fails, so every other way out of it returns 0, and not the status of its last command.
func (b *sh) body(block *bcode.Block) {
	b.block(block)

	if !b.canFail || len(block.Commands) > 0 && leaves(block.Commands[len(block.Commands)-1]) {
		return
	}

	b.indent++
	b.print("return 0")
	b.indent--
}

func leaves(cmd bcode.Command) bool {
	switch cmd.(type) {
	case *bcode.Return, *bcode.Fail:
		return true
	}

	return false
}

func (b *sh) block(block *bcode.Block) {
	b.indent++
	defer func() { b.indent-- }()

	// sh rejects empty function and if bodies
	if len(block.Commands) == 0 {
		b.print(":")
	}

	for _, c := range block.Commands {
		switch cmd := c.(type) {
		case *bcode.Assignment:
			if cmd.Var.Type().IsArray() {
				b.assignArray(cmd.Var.Name, cmd.Global, cmd.Value)
				continue
			}

			// no local can hide a G_ name, so a plain assignment reaches the global
			if !cmd.Global {
				b.local(cmd.Var.Name)
			}
			b.print(cmd.Var.Name + "=" + b.atom(cmd.Value))

		case *bcode.SetElement:
			// the element is a local of this function already, or the array is a global
			b.useFunc("checkIndex")
			b.print("lsh__checkIndex " + b.atom(cmd.Index) + " " + arrayLength(cmd.Array.Name) + " " + b.location(cmd.Location))
			b.print("L_v=" + b.atom(cmd.Value))
			b.print(`eval "E$(( ` + b.arith(cmd.Index) + ` ))_` + cmd.Array.Name + `=\$L_v"`)

		case *bcode.Func:
			call := b.call(cmd)
			if !cmd.Try {
				b.print(call)
			} else if len(b.active) == 0 {
				// L_err still holds the message of the failed call
				b.print(call + " || return 1")
			} else {
				b.print(call + " || {")
				b.indent++
				b.stop(0)
				b.print("return 1")
				b.indent--
				b.print("}")
			}

			b.results(cmd)

		case *bcode.Catch:
			// with nothing to run after a successful call, the else would be empty
			if len(cmd.Call.Return) == 0 && len(cmd.Then.Commands) == 0 {
				b.print("if ! " + b.call(cmd.Call) + "; then")
			} else {
				b.print("if " + b.call(cmd.Call) + "; then")
				b.indent++
				b.results(cmd.Call)
				b.indent--
				if len(cmd.Then.Commands) > 0 {
					b.block(cmd.Then)
				}
				b.print("else")
			}

			b.block(cmd.Block)
			b.print("fi")

		case *bcode.Fail:
			b.print("L_err=" + b.atom(cmd.Message))
			b.stop(0)
			b.print("return 1")

		case *bcode.If:
			b.print("if [ " + b.atom(cmd.Condition) + " = true ]; then")

			b.block(cmd.Block)

			if cmd.Else != nil {
				b.print("else")
				b.block(cmd.Else)
			}

			b.print("fi")

		case *bcode.While:
			if cmd.Condition == nil {
				b.print("while true; do")
			} else {
				// the check is in the condition list, so continue runs it too
				b.print("while")
				b.block(cmd.Check)
				b.indent++
				b.print("[ " + b.atom(cmd.Condition) + " = true ]")
				b.indent--
				b.print("do")
			}

			b.loops++
			b.block(cmd.Block)
			b.loops--

			b.print("done")

		case *bcode.ForEach:
			// the words of a for are expanded once, that reads the elements before the loop.
			// The arguments of the function are bound already, so they can be replaced.
			b.useFunc("words")
			b.local(cmd.Element.Name)
			b.print("lsh__words " + cmd.Array.Name)
			b.print(`eval "set -- $L_w"`)
			b.print("for " + cmd.Element.Name + ` in "$@"; do`)

			b.loops++
			b.block(cmd.Block)
			b.loops--

			b.print("done")

		case *bcode.Break:
			b.stopForJump()
			b.print("break")

		case *bcode.Continue:
			b.stopForJump()
			b.print("continue")

		case *bcode.Return:
			for i, val := range cmd.Values {
				ret := "L_ret" + strconv.Itoa(i)
				if val.Type().IsArray() {
					b.copyArray(ret, true, val.Name, "0", arrayLength(val.Name))
				} else {
					b.print(ret + "=" + b.atom(val))
				}
			}
			b.stop(0)

			if b.canFail {
				b.print("return 0")
			} else {
				b.print("return")
			}

		case *bcode.Cmd:
			b.cmd(cmd)

		case *bcode.ReadLines:
			b.readLines(cmd)

		case *bcode.Params:
			b.params(cmd.Vars)

		case *bcode.Code:
			b.useHelpersIn(cmd.Code)
			b.print(cmd.Code)

		case *bcode.Append:
			arr := cmd.Array.(*bcode.VarValue)

			if arr.Name != cmd.Target.Name {
				b.copyArray(cmd.Target.Name, false, arr.Name, "0", arrayLength(arr.Name))
			}

			for _, p := range cmd.Elements {
				b.print("L_v=" + b.atom(p))
				b.appendElement(cmd.Target.Name, "$L_v")
			}

		default:
			fmt.Printf("no valid statement in sh transpiler %T\n", c)
		}
	}
}

// appendElement adds the value of the variable reference value to the end of array
func (b *sh) appendElement(array, value string) {
	if !isGlobal(array) {
		b.localArray(array)
		b.print(`[ "$N_` + array + `" -lt "$C_` + array + `" ] || { eval "local E${N_` + array + `}_` + array + `"; C_` + array + `=$(( N_` + array + ` + 1 )); }`)
	}
	b.print(`eval "E${N_` + array + `}_` + array + `=\` + value + `"`)
	b.print("N_" + array + "=$(( N_" + array + " + 1 ))")
}

// assignArray makes name a copy of the array value
func (b *sh) assignArray(name string, global bool, value bcode.Atom) {
	switch v := value.(type) {
	case *bcode.ArrayValue:
		n := strconv.Itoa(len(v.Values))
		if !global && len(v.Values) > 0 {
			b.localArray(name)
			elements := []string{}
			for i := range v.Values {
				elements = append(elements, element(i, name))
			}
			b.print(`[ "$C_` + name + `" -ge ` + n + ` ] || { local ` + strings.Join(elements, " ") + "; C_" + name + "=" + n + "; }")
		} else if !global {
			b.localArray(name)
		}

		words := []string{"N_" + name + "=" + n}
		for i, val := range v.Values {
			words = append(words, element(i, name)+"="+b.atom(val))
		}
		b.print(strings.Join(words, " "))

	case *bcode.VarValue:
		b.copyArray(name, global, v.Name, "0", arrayLength(v.Name))

	case *bcode.ArgsValue:
		b.usesArgs = true
		b.copyArray(name, global, "L_args", "0", `"$N_L_args"`)

	case *bcode.Convert:
		// the elements of ints and bools are already text
		b.copyArray(name, global, v.Value.Name, "0", arrayLength(v.Value.Name))

	case *bcode.Slice:
		from, to := b.atom(v.From), b.atom(v.To)
		b.useFunc("checkSlice")
		b.print("lsh__checkSlice " + from + " " + to + " " + arrayLength(v.Value.Name) + " " + b.location(v.Location))
		b.copyArray(name, global, v.Value.Name, from, "$(( "+b.arith(v.To)+" - "+b.arith(v.From)+" ))")

	case *bcode.Chars:
		b.useFunc("strChars")
		b.print("lsh__strChars " + b.atom(v.Value))
		b.copyArray(name, global, "L_ret0", "0", `"$N_L_ret0"`)

	default:
		panic(fmt.Sprintf("no array value %T", value))
	}
}

// copyArray makes dst a copy of the n elements of src from from on
func (b *sh) copyArray(dst string, global bool, src, from, n string) {
	capacity := `""`
	if !global && !isGlobal(dst) {
		b.localArray(dst)
		capacity = `"$C_` + dst + `"`
	}

	b.useFunc("arrayCode")
	b.print("lsh__arrayCode " + dst + " " + n + " " + capacity + " " + src + " " + from)
	b.print(`eval "$L_w"`)
}

// isGlobal is true for the globals of the script and the results of calls, they are never
// locals
func isGlobal(name string) bool {
	return strings.HasPrefix(name, "G_") || strings.HasPrefix(name, "L_ret") || name == "L_args"
}

func element(i int, array string) string {
	return "E" + strconv.Itoa(i) + "_" + array
}

func (b *sh) atom(a bcode.Atom) string {
	switch at := a.(type) {
	case *bcode.Add:
		if at.Left.Type().Is(&common.BasicType{Type: common.String}) {
			// both atoms are quoted words, putting them side by side concatenates them
			return b.atom(at.Left) + b.atom(at.Right)
		}
		return "$(( " + b.arith(at.Left) + " + " + b.arith(at.Right) + " ))"

	case *bcode.Sub:
		return "$(( " + b.arith(at.Left) + " - " + b.arith(at.Right) + " ))"

	case *bcode.Minus:
		return "$(( -" + b.arith(at.Expression) + " ))"

	case *bcode.Mul:
		return "$(( " + b.arith(at.Left) + " * " + b.arith(at.Right) + " ))"

	case *bcode.Div:
		return b.divide(at.Left, at.Right, "/", at.Location)

	case *bcode.Mod:
		return b.divide(at.Left, at.Right, "%", at.Location)

	// L_c is read right away, bcode assigns every comparison to a variable
	case *bcode.Equal:
		return b.test("[ " + b.atom(at.Left) + " " + equalOp(at.Left) + " " + b.atom(at.Right) + " ]")

	case *bcode.NotEqual:
		return b.test("! [ " + b.atom(at.Left) + " " + equalOp(at.Left) + " " + b.atom(at.Right) + " ]")

	case *bcode.LessThan:
		return b.test("[ " + b.atom(at.Left) + " -lt " + b.atom(at.Right) + " ]")

	case *bcode.LessThanEqual:
		return b.test("[ " + b.atom(at.Left) + " -le " + b.atom(at.Right) + " ]")

	case *bcode.GreaterThan:
		return b.test("[ " + b.atom(at.Left) + " -gt " + b.atom(at.Right) + " ]")

	case *bcode.GreaterThanEqual:
		return b.test("[ " + b.atom(at.Left) + " -ge " + b.atom(at.Right) + " ]")

	case *bcode.Not:
		return b.test("[ " + b.atom(at.Expression) + " = false ]")

	// the str helpers return in L_ret0, it's safe to read because bcode assigns
	// every Len, Index, Slice, Chars and Convert to a variable right away
	case *bcode.Convert:
		// ints and bools are already text
		if !at.Value.Type().IsArray() {
			return b.atom(at.Value)
		}

		b.useFunc("formatArray")
		b.useFunc("words")
		b.print("lsh__words " + at.Value.Name)
		b.print(`eval "lsh__formatArray $L_w"`)
		return `"$L_ret0"`

	case *bcode.Slice:
		b.useFunc("strSlice")
		b.print("lsh__strSlice " + b.atom(at.Value) + " " + b.atom(at.From) + " " + b.atom(at.To) + " " + b.location(at.Location))
		return `"$L_ret0"`

	case *bcode.Len:
		if !at.Parameter.Type().IsArray() {
			b.useFunc("strLen")
			b.print("lsh__strLen " + b.atom(at.Parameter))
			return `"$L_ret0"`
		}
		return arrayLength(at.Parameter.Name)

	case *bcode.Index:
		position := b.atom(at.Position)
		if !at.Value.Type().IsArray() {
			b.useFunc("strIndex")
			b.print("lsh__strIndex " + b.atom(at.Value) + " " + position + " " + b.location(at.Location))
			return `"$L_ret0"`
		}

		b.useFunc("checkIndex")
		b.print("lsh__checkIndex " + position + " " + arrayLength(at.Value.Name) + " " + b.location(at.Location))
		b.print(`eval "L_e=\$E$(( ` + b.arith(at.Position) + ` ))_` + at.Value.Name + `"`)
		return `"$L_e"`

	case *bcode.NumberValue:
		return strconv.Itoa(at.Value)

	case *bcode.StringValue:
		return quote(at.Value)

	case *bcode.BoolValue:
		return strconv.FormatBool(at.Value)

	case *bcode.VarValue:
		if at.Type().IsArray() {
			panic("an array has no sh word: " + at.Name)
		}
		return "\"$" + at.Name + "\""

	case *bcode.EnvVarValue:
		return "\"$" + at.Name + "\""

	case *bcode.ErrorValue:
		return `"$L_err"`

	default:
		fmt.Printf("no valid atom %T\n", at)
	}
	return "unknown"
}

// divide prints the division and returns its result, it's read right away like the result of a
// comparison. dash and old versions of bash crash when they divide the smallest int by -1.
func (b *sh) divide(left, right bcode.Value, op string, l *common.Location) string {
	number, isLiteral := right.(*bcode.NumberValue)
	if isLiteral && number.Value != 0 {
		return "$(( " + b.arith(left) + " " + op + " " + b.arith(right) + " ))"
	}

	byMinusOne := "0"
	if op == "/" {
		byMinusOne = "$(( -" + b.arith(left) + " ))"
	}

	b.useFunc("divByZero")
	b.print("case " + b.atom(right) + " in")
	b.print("  0) lsh__divByZero " + b.location(l) + " ;;")
	b.print("  -1) L_q=" + byMinusOne + " ;;")
	b.print("  *) L_q=$(( " + b.arith(left) + " " + op + " " + b.arith(right) + " )) ;;")
	b.print("esac")

	return `"$L_q"`
}

// test prints the test of a comparison, its result is in L_c
func (b *sh) test(condition string) string {
	b.print("if " + condition + "; then L_c=true; else L_c=false; fi")
	return `"$L_c"`
}

func quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

// arith is the operand of an arithmetic expansion, a variable goes in by its name
func (b *sh) arith(a bcode.Atom) string {
	if v, isVar := a.(*bcode.VarValue); isVar {
		return v.Name
	}
	return b.atom(a)
}

// params binds the positional arguments. call passes an array as its length followed by
// its elements, so every later position depends on that length.
func (b *sh) params(vars []*bcode.VarValue) {
	pos := 1
	lengths := ""

	for _, v := range vars {
		at := strconv.Itoa(pos) + lengths

		if v.Type().IsArray() {
			b.localArray(v.Name)
			b.useFunc("arrayCode")
			if lengths == "" {
				b.print("N_" + v.Name + `="${` + at + `}"`)
			} else {
				b.print(`eval "N_` + v.Name + `=\"\${$(( ` + at + ` ))}\""`)
			}
			b.print("lsh__arrayCode " + v.Name + ` "$N_` + v.Name + `" "$C_` + v.Name + `" "" $(( ` + at + ` + 1 ))`)
			b.print(`eval "$L_w"`)
			lengths += "+N_" + v.Name
		} else {
			b.local(v.Name)
			if lengths == "" {
				b.print(v.Name + `="${` + at + `}"`)
			} else {
				b.print(`eval "` + v.Name + `=\"\${$(( ` + at + ` ))}\""`)
			}
		}

		pos++
	}
}

func arrayLength(name string) string {
	return `"$N_` + name + `"`
}

func (b *sh) location(l *common.Location) string {
	return quote(l.String())
}

// equalOp picks the test operator for == and !=, -eq only accepts integers.
func equalOp(v bcode.Value) string {
	if v.Type().Is(&common.BasicType{Type: common.Int}) {
		return "-eq"
	}
	return "="
}

// call returns the call of f. With an array argument, it sets the positional parameters
// first, the elements are words that only eval can make.
func (b *sh) call(f *bcode.Func) string {
	name := b.funcName(f)

	hasArray := false
	for _, p := range f.Parameters {
		if p.Type().IsArray() {
			hasArray = true
		}
	}

	if !hasArray {
		params := []string{}
		for _, p := range f.Parameters {
			params = append(params, b.atom(p))
		}
		return strings.TrimSpace(name + " " + strings.Join(params, " "))
	}

	b.setArgs(f.Parameters)
	return name + ` "$@"`
}

// setArgs sets the positional parameters to the values, an array as its length followed by
// its elements
func (b *sh) setArgs(values []bcode.Value) {
	words := []string{}
	set := "set --"

	flush := func() {
		b.print(strings.Join(append([]string{set}, words...), " "))
		words = nil
		set = `set -- "$@"`
	}

	for _, p := range values {
		if !p.Type().IsArray() {
			words = append(words, b.atom(p))
			continue
		}

		v, isVar := p.(*bcode.VarValue)
		if !isVar {
			panic("arrays must always be var values")
		}

		words = append(words, arrayLength(v.Name))
		flush()
		b.useFunc("words")
		b.print("lsh__words " + v.Name)
		b.print(`eval "set -- \"\$@\" $L_w"`)
	}

	if len(words) > 0 {
		flush()
	}
}

// results copies the results of a call out of L_ret, the next call overwrites them
func (b *sh) results(f *bcode.Func) {
	for i, rpn := range f.Return {
		ret := "L_ret" + strconv.Itoa(i)
		if rpn.Type().IsArray() {
			b.copyArray(rpn.Name, false, ret, "0", arrayLength(ret))
			continue
		}

		b.local(rpn.Name)
		b.print(rpn.Name + `="$` + ret + `"`)
	}
}

// funcName gives helpers a double underscore, a namespace never starts with one, so
// user functions can't replace them.
func (b *sh) funcName(f *bcode.Func) string {
	if f.Namespace == "" {
		b.useFunc(f.Name)
		return "lsh__" + f.Name
	}

	if !b.defined[f.FullName()] {
		b.errors = append(b.errors, &ast.ASTError{Location: f.Location, Message: fmt.Sprintf("function %v has no sh definition", f.Name)})
	}

	return "lsh_" + f.FullName()
}

func (b *sh) useFunc(name string) {
	if b.usedFuncs[name] {
		return
	}
	b.usedFuncs[name] = true

	f, isHelper := funcs[name]
	if isHelper {
		for _, u := range f.uses {
			b.useFunc(u)
		}
	}
}

var helperCall = regexp.MustCompile(`\blsh__([A-Za-z0-9]+)`)

// useHelpersIn finds the helpers that the sh body of an external function calls, like
// lsh__strLen in std.
func (b *sh) useHelpersIn(code string) {
	for _, m := range helperCall.FindAllStringSubmatch(code, -1) {
		_, isHelper := funcs[m[1]]
		if isHelper {
			b.useFunc(m[1])
		}
	}
}

func (b *sh) print(line string) {
	prefix := strings.Repeat("  ", b.indent)
	b.lines = append(b.lines, prefix+line)
}
