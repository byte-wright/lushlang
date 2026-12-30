package c

import (
	"strings"

	"github.com/byte-wright/lush/internal/bcode"
)

// temps counts where the temps of a function are set and read
type temps struct {
	sets   map[string]int
	reads  map[string]int
	setIn  map[string]*bcode.Block
	readIn map[string]*bcode.Block
}

// movedTemps returns the temps that are set once and read once, in the same block. After the
// read nobody needs the value, so it moves instead of getting a second reference. With one, the
// next change of an array would copy it. A temp that is set outside of a loop and read in it
// has to keep its value for the next iteration.
func movedTemps(body *bcode.Block) map[string]bool {
	t := &temps{
		sets:   map[string]int{},
		reads:  map[string]int{},
		setIn:  map[string]*bcode.Block{},
		readIn: map[string]*bcode.Block{},
	}
	t.block(body)

	moved := map[string]bool{}
	for name, sets := range t.sets {
		if strings.HasPrefix(name, "L_t") && sets == 1 && t.reads[name] == 1 && t.setIn[name] == t.readIn[name] {
			moved[name] = true
		}
	}

	return moved
}

func (t *temps) set(b *bcode.Block, v *bcode.VarValue) {
	if v != nil {
		t.sets[v.Name]++
		t.setIn[v.Name] = b
	}
}

func (t *temps) read(b *bcode.Block, atoms ...bcode.Atom) {
	for _, a := range atoms {
		v, isVar := a.(*bcode.VarValue)
		if isVar {
			t.reads[v.Name]++
			t.readIn[v.Name] = b
			continue
		}
		t.read(b, operands(a)...)
	}
}

func (t *temps) block(b *bcode.Block) {
	if b == nil {
		return
	}

	for _, command := range b.Commands {
		switch cmd := command.(type) {
		case *bcode.Assignment:
			t.read(b, cmd.Value)
			t.set(b, cmd.Var)

		case *bcode.SetElement:
			t.read(b, cmd.Array, cmd.Index, cmd.Value)

		case *bcode.Append:
			t.read(b, cmd.Array)
			for _, el := range cmd.Elements {
				t.read(b, el)
			}
			t.set(b, cmd.Target)

		case *bcode.Func:
			t.call(b, cmd)
			for _, r := range cmd.Return {
				t.set(b, r)
			}

		case *bcode.Catch:
			t.call(b, cmd.Call)
			for _, r := range cmd.Call.Return {
				t.set(cmd.Then, r)
			}
			t.block(cmd.Then)
			t.block(cmd.Block)

		case *bcode.Fail:
			t.read(b, cmd.Message)

		case *bcode.Return:
			for _, v := range cmd.Values {
				t.read(b, v)
			}

		case *bcode.If:
			t.read(b, cmd.Condition)
			t.block(cmd.Block)
			t.block(cmd.Else)

		case *bcode.While:
			t.block(cmd.Check)
			t.block(cmd.Block)

		case *bcode.ForEach:
			t.read(b, cmd.Array)
			t.set(cmd.Block, cmd.Element)
			t.block(cmd.Block)

		case *bcode.ReadLines:
			t.set(cmd.Block, cmd.Line)
			t.block(cmd.Block)

		case *bcode.Cmd:
			t.cmd(b, cmd)
		}
	}
}

func (t *temps) call(b *bcode.Block, f *bcode.Func) {
	for _, p := range f.Parameters {
		t.read(b, p)
	}
}

func (t *temps) cmd(b *bcode.Block, cmd *bcode.Cmd) {
	for _, p := range cmd.Procs {
		atoms := []bcode.Atom{p.Name}
		for _, arg := range p.Args {
			if arg.Source == nil {
				atoms = append(atoms, arg.Value)
			}
		}
		for _, env := range p.Env {
			atoms = append(atoms, env.Value)
		}
		if p.Dir != nil {
			atoms = append(atoms, p.Dir)
		}
		if p.Stdin != nil && p.Stdin.Value != nil {
			atoms = append(atoms, p.Stdin.Value)
		}

		for _, out := range []*bcode.ProcOutput{p.Stdout, p.Stderr} {
			if out == nil {
				continue
			}
			if out.Path != nil {
				atoms = append(atoms, out.Path)
			}
			t.set(b, out.Var)
			if out.Text != out.Var {
				t.set(b, out.Text)
			}
		}
		t.read(b, atoms...)
	}

	t.block(cmd.Body)
}

func operands(a bcode.Atom) []bcode.Atom {
	switch at := a.(type) {
	case *bcode.Add:
		return []bcode.Atom{at.Left, at.Right}
	case *bcode.Sub:
		return []bcode.Atom{at.Left, at.Right}
	case *bcode.Mul:
		return []bcode.Atom{at.Left, at.Right}
	case *bcode.Div:
		return []bcode.Atom{at.Left, at.Right}
	case *bcode.Mod:
		return []bcode.Atom{at.Left, at.Right}
	case *bcode.Equal:
		return []bcode.Atom{at.Left, at.Right}
	case *bcode.NotEqual:
		return []bcode.Atom{at.Left, at.Right}
	case *bcode.LessThan:
		return []bcode.Atom{at.Left, at.Right}
	case *bcode.LessThanEqual:
		return []bcode.Atom{at.Left, at.Right}
	case *bcode.GreaterThan:
		return []bcode.Atom{at.Left, at.Right}
	case *bcode.GreaterThanEqual:
		return []bcode.Atom{at.Left, at.Right}
	case *bcode.Minus:
		return []bcode.Atom{at.Expression}
	case *bcode.Not:
		return []bcode.Atom{at.Expression}
	case *bcode.Len:
		return []bcode.Atom{at.Parameter}
	case *bcode.Convert:
		return []bcode.Atom{at.Value}
	case *bcode.Chars:
		return []bcode.Atom{at.Value}
	case *bcode.Index:
		return []bcode.Atom{at.Value, at.Position}
	case *bcode.Slice:
		return []bcode.Atom{at.Value, at.From, at.To}
	case *bcode.ArrayValue:
		return at.Values
	}

	return nil
}
