package c

import (
	"slices"
	"strconv"

	"github.com/byte-wright/lush/internal/bcode"
)

// activeCmd is a cmd whose body is being translated. Leaving the body early has to stop its
// procs.
type activeCmd struct {
	name string
	pipe string
	// loops is the number of loops around the cmd, a break at that depth leaves it
	loops int
}

func (c *compiler) cmd(st *bcode.Cmd) {
	c.usesCmd = true
	name := "L_c" + strconv.Itoa(len(c.fn.cmds)+1)
	c.fn.cmds = append(c.fn.cmds, name)

	procs := map[*bcode.Proc]string{}
	for i, p := range st.Procs {
		procs[p] = name + ".procs[" + strconv.Itoa(i) + "]"
	}

	c.print("lsh_cmdNew(&" + name + ", " + strconv.Itoa(len(st.Procs)) + ");")
	for _, p := range st.Procs {
		c.start(name, p, procs)
	}

	if st.Pipe != nil {
		c.fn.active = append(c.fn.active, &activeCmd{name: name, pipe: st.Pipe.Name, loops: c.fn.loops})
		c.print("{")
		c.block(st.Body)
		c.print("}")
		c.fn.active = c.fn.active[:len(c.fn.active)-1]
	}

	c.print("lsh_cmdWait(&" + name + ");")
	for _, p := range st.Procs {
		c.print(c.variable(p.Code) + " = " + procs[p] + ".code;")
		if p.Stopped != nil {
			c.print(c.variable(p.Stopped) + " = " + procs[p] + ".stopped;")
		}
		c.collect(p.Stdout, procs[p]+".out")
		c.collect(p.Stderr, procs[p]+".err")
	}
	c.print("lsh_cmdFree(&" + name + ");")
}

// start fills in the next proc of the cmd and starts it, its sources are running already
func (c *compiler) start(cmd string, p *bcode.Proc, procs map[*bcode.Proc]string) {
	c.print("{")
	c.indent++
	c.print("lsh_proc *p = lsh_cmdProc(&" + cmd + ");")

	c.print("lsh_arrAdd(&p->args, (lsh_val){.s = " + c.ownedStr(p.Name) + "});")
	for _, arg := range p.Args {
		switch {
		case arg.Source != nil:
			c.print("lsh_procPath(p, &" + procs[arg.Source] + ");")
		case arg.Spread:
			c.print("lsh_arrAddAll(&p->args, " + c.borrowed(arg.Value) + ");")
		default:
			c.print("lsh_arrAdd(&p->args, (lsh_val){.s = " + c.ownedStr(arg.Value) + "});")
		}
	}

	for _, env := range p.Env {
		c.print("lsh_procEnv(p, " + quote(env.Name) + ", " + c.ownedStr(env.Value) + ");")
	}
	if p.Dir != nil {
		c.print("p->dir = " + c.ownedStr(p.Dir) + ";")
	}

	if p.Stdin != nil {
		switch p.Stdin.Kind {
		case bcode.InputString:
			c.print("p->in = (lsh_stream){LSH_TEXT, " + c.ownedStr(p.Stdin.Value) + ", -1};")
		case bcode.InputFile:
			c.print("p->in = (lsh_stream){LSH_FILE, " + c.ownedStr(p.Stdin.Value) + ", -1};")
		case bcode.InputSource:
			c.print("lsh_procStdin(p, &" + procs[p.Stdin.Source] + ");")
		}
	}
	c.output("p->out", p.Stdout)
	c.output("p->err", p.Stderr)

	c.print("lsh_cmdStart(&" + cmd + ", p);")
	c.indent--
	c.print("}")
}

func (c *compiler) output(stream string, out *bcode.ProcOutput) {
	if out == nil {
		return
	}

	kinds := map[bcode.OutputKind]string{
		bcode.OutCollect: "LSH_COLLECT",
		bcode.OutPipe:    "LSH_PIPE",
		bcode.OutFile:    "LSH_FILE",
		bcode.OutAppend:  "LSH_APPEND",
		bcode.OutDiscard: "LSH_DISCARD",
		bcode.OutStdout:  "LSH_STDOUT",
	}

	path := "NULL"
	if out.Path != nil {
		path = c.ownedStr(out.Path)
	}
	c.print(stream + " = (lsh_stream){" + kinds[out.Kind] + ", " + path + ", -1};")
}

func (c *compiler) collect(out *bcode.ProcOutput, stream string) {
	if out == nil || out.Kind != bcode.OutCollect {
		return
	}

	text := out.Text
	if out.Var.T.IsArray() {
		c.print(assign("as", c.variable(out.Var), "lsh_cmdLines(&"+stream+")"))
	} else {
		text = out.Var
	}

	if text != nil {
		c.print(assign("s", c.variable(text), "lsh_cmdText(&"+stream+")"))
	}
}

// ownedStr is the text of a value of a basic type, with a reference
func (c *compiler) ownedStr(v bcode.Value) string {
	k := kindOf(v.Type())
	if k == "s" {
		return c.owned(v)
	}

	return toStr(k, c.borrowed(v))
}

// pipeCmd returns the cmd that a pipe belongs to
func (c *compiler) pipeCmd(pipe *bcode.VarValue) string {
	for _, a := range c.fn.active {
		if a.pipe == pipe.Name {
			return a.name
		}
	}

	panic("no active cmd has the pipe " + pipe.Name)
}

// stopForJump stops the cmds that a break or continue of the innermost loop leaves, the
// innermost first
func (c *compiler) stopForJump() {
	for _, a := range slices.Backward(c.fn.active) {
		if a.loops >= c.fn.loops {
			c.print("lsh_cmdStop(&" + a.name + ");")
		}
	}
}
