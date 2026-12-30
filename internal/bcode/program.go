package bcode

import (
	"github.com/byte-wright/lush/internal/common"
)

type Program struct {
	Main   *Block
	Funcs  []*FuncDef
	varIdx int
}

func (p *Program) nextVar() int {
	p.varIdx++
	return p.varIdx
}

type FuncDef struct {
	Namespace string
	Name      string
	Params    []*Param
	// Returns doesn't hold the error of a function that can fail
	Returns []common.Type
	Body    *Block
	CanFail bool
	// Target is the dialect of an external function's code, empty for the others
	Target string
}

func (fd *FuncDef) FullName() string {
	return funcName(fd.Namespace, fd.Name)
}

type Param struct {
	Name string
	Type common.Type
}
