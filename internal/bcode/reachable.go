package bcode

// Reachable returns the full names of the functions that main calls, directly or through
// other functions. A backend only emits these, so a call to a function without code for its
// target is only an error where it can run.
func Reachable(p *Program) map[string]bool {
	defs := map[string][]*FuncDef{}
	for _, fd := range p.Funcs {
		defs[fd.FullName()] = append(defs[fd.FullName()], fd)
	}

	reached := map[string]bool{}

	var visit func(block *Block)
	call := func(f *Func) {
		if f.Namespace == "" || reached[f.FullName()] {
			return
		}

		reached[f.FullName()] = true
		for _, fd := range defs[f.FullName()] {
			visit(fd.Body)
		}
	}

	visit = func(block *Block) {
		if block == nil {
			return
		}

		for _, c := range block.Commands {
			switch cmd := c.(type) {
			case *Func:
				call(cmd)
			case *Catch:
				call(cmd.Call)
				visit(cmd.Block)
				visit(cmd.Then)
			case *If:
				visit(cmd.Block)
				visit(cmd.Else)
			case *While:
				visit(cmd.Check)
				visit(cmd.Block)
			case *ForEach:
				visit(cmd.Block)
			case *Cmd:
				visit(cmd.Body)
			case *ReadLines:
				visit(cmd.Block)
			}
		}
	}

	visit(p.Main)

	return reached
}
