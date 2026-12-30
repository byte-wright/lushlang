package sh

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/byte-wright/lush/internal/ast"
	"github.com/byte-wright/lush/internal/bcode"
)

// activeCmd is a cmd whose body is being translated. Leaving the body early has to stop
// its procs.
type activeCmd struct {
	cmd   *bcode.Cmd
	files string
	fd    int
	// loops is the number of loops around the cmd, a break at that depth leaves it
	loops int
}

// The procs are jobs with exec, so a signal reaches the command and not a subshell. exec
// also skips the script's functions and builtins. A FIFO only opens when both sides open
// it, so the opens of a pipe rendezvous in the background jobs and the reader.
func (b *sh) cmd(st *bcode.Cmd) {
	main := st.Procs[len(st.Procs)-1]
	files := ""

	if needsFiles(st) {
		files = main.Code.Name + "_f"
		b.useFunc("cmdInit")
		b.local(files)
		b.print("lsh__cmdInit")
		b.print("L_cmd_seq=$(( L_cmd_seq + 1 ))")
		b.print(files + "=\"$L_cmd_dir/$L_cmd_seq\"")
	}

	fifos := []string{}
	for i, p := range st.Procs {
		if p.Stdin != nil && p.Stdin.Kind == bcode.InputString {
			b.print("printf '%s' " + b.atom(p.Stdin.Value) + " > " + file(files, i, "i"))
		}

		if pipeOf(p) != "" {
			fifos = append(fifos, file(files, i, "p"))
		}
	}

	if len(fifos) > 0 {
		b.print("mkfifo " + strings.Join(fifos, " ") + " || exit 2")
	}

	index := map[*bcode.Proc]int{}
	for i, p := range st.Procs {
		index[p] = i
		// the command of the statement runs in the foreground when nothing reads it, so
		// it gets Ctrl-C like any command and a program like ssh can handle it
		b.start(p, i, index, files, i < len(st.Procs)-1 || st.Pipe != nil)
	}

	if st.Pipe != nil {
		b.runBody(st, main, files)
	}

	b.waitSources(st)

	for i, p := range st.Procs {
		b.collect(p.Stdout, file(files, i, "o"))
		b.collect(p.Stderr, file(files, i, "e"))
	}

	if files != "" {
		b.print(`rm -f "$` + files + `".*`)
	}
}

func needsFiles(st *bcode.Cmd) bool {
	for _, p := range st.Procs {
		if p.Stdin != nil && p.Stdin.Kind == bcode.InputString {
			return true
		}

		for _, out := range []*bcode.ProcOutput{p.Stdout, p.Stderr} {
			if out != nil && (out.Kind == bcode.OutCollect || out.Kind == bcode.OutPipe) {
				return true
			}
		}
	}

	return false
}

// file is the path of a temp file of the statement, of proc i
func file(files string, i int, kind string) string {
	return `"$` + files + "." + strconv.Itoa(i) + kind + `"`
}

func pid(p *bcode.Proc) string {
	return p.Code.Name + "_p"
}

// pipeOf returns the redirection of the proc's pipe, "" without one
func pipeOf(p *bcode.Proc) string {
	switch {
	case p.Stdout != nil && p.Stdout.Kind == bcode.OutPipe:
		return ">"
	case p.Stderr != nil && p.Stderr.Kind == bcode.OutPipe:
		return "2>"
	}

	return ""
}

func (b *sh) start(p *bcode.Proc, i int, index map[*bcode.Proc]int, files string, background bool) {
	job := "( "

	// dash and busybox keep ignoring SIGINT in a background job, there the traps of
	// cmdInit stop it
	if background {
		job += "trap - INT QUIT; "
	}

	// dash exits with 2 when cd or a redirection fails, bash with 1. cd comes after the
	// redirections, a relative path is in the script's working directory and its error
	// goes to the stderr of the command.
	body := ""
	if p.Dir != nil {
		body += "CDPATH= cd -- " + b.atom(p.Dir) + " || exit 1; "
	}

	// one export expands all values before it sets one, an env var named like a
	// variable of the script can't change the next value
	if len(p.Env) > 0 {
		env := []string{}
		for _, e := range p.Env {
			env = append(env, e.Name+"="+b.atom(e.Value))
		}
		body += "export " + strings.Join(env, " ") + "; "
	}

	body += b.exec(p, index, files)
	if redirs := b.redirections(p, i, index, files); redirs != "" {
		// exec replaces the job with the redirections of the group in place
		body = "{ " + body + "; }" + redirs + " || exit 1"
	}
	job += body + " )"

	// the pipe opens first, when another redirection fails before, its reader would wait
	// forever
	if op := pipeOf(p); op != "" {
		job += " " + op + " " + file(files, i, "p")
	}

	if !background {
		b.local(p.Code.Name)
		b.print(job)
		b.print(p.Code.Name + "=$?")
		return
	}

	// A job that gets a signal right after its fork, before it resets the traps, runs the
	// traps of the script, this tells it that it's not the script. A TERM in that moment
	// would only set the trap's flag, and the job would go on, it has the default action
	// from the start.
	b.local(pid(p))
	b.print("L_cmd_fork=1")
	b.print("trap - TERM")
	if p.Stdin == nil {
		// dash and busybox open /dev/null as stdin of a background job before its
		// redirections, so it gets the script's stdin from a copy. The group puts the old fd
		// back. A closed stdin can't be copied, the job reads /dev/null then. As a redirection
		// of the group, the failed copy would skip the job, and its reader would wait forever.
		b.print("{")
		b.print("  { command exec 9<&0 || exec 9< /dev/null; } 2>/dev/null")
		b.print("  " + job + " <&9 9<&- &")
		b.print("} 9< /dev/null")
	} else {
		b.print(job + " &")
	}
	b.print(pid(p) + "=$!")
	b.print("trap 'lsh__cmdSignal TERM 143' TERM")
	b.print("L_cmd_fork=")
}

// exec is the exec of the proc's command. dash's exec takes no --, and busybox's takes a
// name that starts with - as an option, env runs such a name. The words of an array are
// only in the positional parameters, the job inherits them.
func (b *sh) exec(p *bcode.Proc, index map[*bcode.Proc]int, files string) string {
	name, isLiteral := p.Name.(*bcode.StringValue)
	dashed := isLiteral && strings.HasPrefix(name.Value, "-")

	spread := false
	for _, arg := range p.Args {
		if arg.Spread {
			spread = true
		}
	}

	if isLiteral && !spread {
		exec := "exec"
		if dashed {
			exec = "exec env --"
		}
		return strings.Join(append([]string{exec}, b.words(p, index, files)...), " ")
	}

	b.setProcArgs(p, index, files)

	switch {
	case isLiteral && !dashed:
		return `exec "$@"`
	case isLiteral:
		return `exec env -- "$@"`
	}

	return `case "$1" in -*) exec env -- "$@" ;; *) exec "$@" ;; esac`
}

// words are the name and the arguments of the proc as words
func (b *sh) words(p *bcode.Proc, index map[*bcode.Proc]int, files string) []string {
	words := []string{b.atom(p.Name)}
	for _, arg := range p.Args {
		if arg.Source != nil {
			words = append(words, file(files, index[arg.Source], "p"))
			continue
		}
		words = append(words, b.atom(arg.Value))
	}
	return words
}

// setProcArgs sets the positional parameters to the name and the arguments of the proc
func (b *sh) setProcArgs(p *bcode.Proc, index map[*bcode.Proc]int, files string) {
	words := []string{b.atom(p.Name)}
	set := "set --"

	flush := func() {
		b.print(strings.Join(append([]string{set}, words...), " "))
		words = nil
		set = `set -- "$@"`
	}

	for _, arg := range p.Args {
		switch {
		case arg.Source != nil:
			words = append(words, file(files, index[arg.Source], "p"))
		case arg.Spread:
			flush()
			b.useFunc("words")
			b.print("lsh__words " + arg.Value.(*bcode.VarValue).Name)
			b.print(`eval "set -- \"\$@\" $L_w"`)
		default:
			words = append(words, b.atom(arg.Value))
		}
	}

	if len(words) > 0 {
		flush()
	}
}

// redirections are the redirections of the proc without its pipe. stderr comes before
// stdout, so the error of a file that can't be opened goes where stderr goes.
func (b *sh) redirections(p *bcode.Proc, i int, index map[*bcode.Proc]int, files string) string {
	redirs := []string{}

	if p.Stderr != nil && p.Stderr.Kind != bcode.OutPipe && p.Stderr.Kind != bcode.OutStdout {
		redirs = append(redirs, b.output("2>", p.Stderr, file(files, i, "e")))
	}

	if p.Stdout != nil && p.Stdout.Kind != bcode.OutPipe {
		redirs = append(redirs, b.output(">", p.Stdout, file(files, i, "o")))
	}

	if p.Stderr != nil && p.Stderr.Kind == bcode.OutStdout {
		redirs = append(redirs, "2>&1")
	}

	switch {
	case p.Stdin == nil:
	case p.Stdin.Kind == bcode.InputString:
		redirs = append(redirs, "< "+file(files, i, "i"))
	case p.Stdin.Kind == bcode.InputFile:
		redirs = append(redirs, "< "+b.atom(p.Stdin.Value))
	case p.Stdin.Kind == bcode.InputSource:
		redirs = append(redirs, "< "+file(files, index[p.Stdin.Source], "p"))
	}

	if len(redirs) == 0 {
		return ""
	}

	return " " + strings.Join(redirs, " ")
}

func (b *sh) output(op string, out *bcode.ProcOutput, collected string) string {
	switch out.Kind {
	case bcode.OutCollect:
		return op + " " + collected
	case bcode.OutFile:
		return op + " " + b.atom(out.Path)
	case bcode.OutAppend:
		return op + "> " + b.atom(out.Path)
	}

	return op + " /dev/null"
}

// runBody reads the pipe of the last proc. When the body ends before the pipe's end, the
// proc is stopped. dash only takes the fds 0 to 9 in redirections. The redirection of a
// group gives the pipe an fd that a function called from the body can use for its own
// pipe, the shell puts the old one back after the group. So the fd only depends on the
// bodies around it in the same function. cmdOpen opens the pipe in the group, a
// redirection of the group would skip the body when the open fails.
func (b *sh) runBody(st *bcode.Cmd, main *bcode.Proc, files string) {
	fd := 3 + len(b.active)
	if fd > 9 {
		b.errors = append(b.errors, &ast.ASTError{Location: st.Location, Message: fmt.Sprintf("sh can't read more than %v pipes in each other in one function", 9-3+1)})
	}

	eof := st.Pipe.Name + "_eof"
	b.pipes[st.Pipe.Name] = fd
	b.local(eof)
	b.useFunc("cmdOpen")
	b.print(eof + "=false")
	b.print("{")
	b.indent++
	b.print("lsh__cmdOpen " + strconv.Itoa(fd) + " " + file(files, len(st.Procs)-1, "p"))
	b.indent--

	b.active = append(b.active, &activeCmd{cmd: st, files: files, fd: fd, loops: b.loops})
	b.block(st.Body)
	b.active = b.active[:len(b.active)-1]

	// SIGPIPE would be enough for most commands, but Go programs like docker ignore it. The
	// kill comes before the group closes the pipe, or the command could die of SIGPIPE.
	b.indent++
	b.print(`[ "$` + eof + `" = true ] || kill -TERM "$` + pid(main) + `" 2>/dev/null`)
	b.indent--
	b.print("} " + strconv.Itoa(fd) + "< /dev/null")

	b.local(main.Code.Name)
	b.local(main.Stopped.Name)
	b.print(`wait "$` + pid(main) + `" 2>/dev/null`)
	b.print(main.Code.Name + "=$?")
	b.print(main.Stopped.Name + "=false")
	b.print(`[ "$` + eof + `" = true ] || ` + main.Stopped.Name + "=true")
}

// waitSources stops the sources after the command they feed has ended, it doesn't read
// them anymore. Without it, docker logs -f would run until its next line. 141 is
// SIGPIPE, a source whose reader went away.
func (b *sh) waitSources(st *bcode.Cmd) {
	sources := st.Procs[:len(st.Procs)-1]

	for _, p := range sources {
		b.print(`kill -TERM "$` + pid(p) + `" 2>/dev/null`)
	}

	for _, p := range sources {
		b.local(p.Code.Name)
		b.local(p.Stopped.Name)
		b.print(`wait "$` + pid(p) + `" 2>/dev/null`)
		b.print(p.Code.Name + "=$?")
		b.print(p.Stopped.Name + "=false")
		b.print(`case "$` + p.Code.Name + `" in 141|143) ` + p.Stopped.Name + "=true ;; esac")
	}
}

// collect reads a collected output after the procs have ended. The file is missing when
// a redirection before it failed, so errors of < are hidden.
func (b *sh) collect(out *bcode.ProcOutput, path string) {
	if out == nil || out.Kind != bcode.OutCollect {
		return
	}

	if !out.Var.Type().IsArray() {
		b.readString(out.Var.Name, path)
		return
	}

	array := out.Var.Name
	b.localArray(array)
	b.local("L_line")
	b.print("N_" + array + "=0")
	b.print(`while IFS= read -r L_line || [ -n "$L_line" ]; do`)
	b.indent++
	b.appendElement(array, "$L_line")
	b.indent--
	b.print("done 2>/dev/null < " + path)

	if out.Text != nil {
		b.readString(out.Text.Name, path)
	}
}

// readString reads the whole file without its last newline. A command substitution removes
// all of them, the x keeps them.
func (b *sh) readString(name, path string) {
	b.usesNl = true
	b.local(name)
	b.print(name + "=$(cat " + path + " 2>/dev/null; printf x)")
	b.print(name + `="${` + name + `%x}"`)
	b.print(name + `="${` + name + `%"$L_nl"}"`)
}

func (b *sh) readLines(r *bcode.ReadLines) {
	fd := strconv.Itoa(b.pipes[r.Pipe.Name])
	line := r.Line.Name
	eof := r.Pipe.Name + "_eof"

	// the redirection is on the read alone, a command in the body keeps the loop's stdin
	b.local(line)
	b.print(`while IFS= read -r ` + line + ` <&` + fd + ` || [ -n "$` + line + `" ] || { ` + eof + `=true; false; }; do`)

	b.loops++
	b.block(r.Block)
	b.loops--

	b.print("done")
}

// stop stops the active cmds from the index from on, the innermost first
func (b *sh) stop(from int) {
	for i := len(b.active) - 1; i >= from; i-- {
		a := b.active[i]

		words := []string{"lsh__cmdStop", strconv.Itoa(a.fd)}
		for _, p := range a.cmd.Procs {
			words = append(words, `"$`+pid(p)+`"`)
		}

		b.useFunc("cmdStop")
		b.print(strings.Join(words, " "))
		b.print(`rm -f "$` + a.files + `".*`)
	}
}

// stopForJump stops the cmds that a break or continue of the innermost loop leaves
func (b *sh) stopForJump() {
	for i, a := range b.active {
		if a.loops >= b.loops {
			b.stop(i)
			return
		}
	}
}
