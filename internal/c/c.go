// Package c translates bcode to C. The program is one file, it starts with the runtime.
//
// Names of the generated code: a variable x is V_x, a temp L_t1, a global G_main_x and a
// function f lsh_main_f. User names start with a lowercase letter and the names of the runtime
// with lsh_ and no namespace, so none of them can collide. The runtime describes who owns the
// references to strings and arrays.
package c

import (
	_ "embed"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/byte-wright/lush/internal/ast"
	"github.com/byte-wright/lush/internal/bcode"
	"github.com/byte-wright/lush/internal/common"
)

//go:embed runtime/core.c
var coreRuntime string

//go:embed runtime/cmd.c
var cmdRuntime string

type compiler struct {
	lines  []string
	indent int
	// defined are the functions that have a C definition
	defined map[string]*bcode.FuncDef
	// literals has the variable of each string literal
	literals     map[string]string
	literalLines []string
	globals      map[string]kind
	usesCmd      bool
	fn           *function
	errors       []*ast.ASTError
}

// function is the state of the function that is translated
type function struct {
	// vars are the C names of the locals. They're declared at the start of the function and
	// dropped at its end.
	vars  []string
	kinds map[string]kind
	// params are the ones that the head of the function declares
	params map[string]bool
	// names has the C names of a variable by its kind
	names map[string]map[kind]string
	// moved are the temps that give their value away when they're read
	moved map[string]bool
	cmds  []string
	// active are the cmds whose bodies are around the current command, loops is the number
	// of loops around it
	active []*activeCmd
	loops  int
	next   int
	// jumps is set when something jumps to the end of the function
	jumps   bool
	canFail bool
}

// kind is the C type of a value: i, b or s, and ai, ab or as for an array of them
type kind string

func kindOf(t common.Type) kind {
	switch tp := t.(type) {
	case *common.ArrayType:
		return "a" + kindOf(tp.ElementType)
	case *common.BasicType:
		switch tp.Type {
		case common.Int:
			return "i"
		case common.Bool:
			return "b"
		case common.String:
			return "s"
		}
	}

	panic(fmt.Sprintf("type %T has no C type", t))
}

func (k kind) isArray() bool {
	return k[0] == 'a'
}

func (k kind) isCounted() bool {
	return k == "s" || k.isArray()
}

func (k kind) element() kind {
	return k[1:]
}

// decl is the type of a declaration, a name follows it
func (k kind) decl() string {
	switch {
	case k == "i":
		return "int64_t "
	case k == "b":
		return "bool "
	case k == "s":
		return "lsh_str *"
	}

	return "lsh_arr *"
}

// ops is the start of the names of the functions for counted values
func (k kind) ops() string {
	if k == "s" {
		return "lsh_str"
	}

	return "lsh_arr"
}

func (k kind) zero() string {
	switch k {
	case "i":
		return "0"
	case "b":
		return "false"
	case "s":
		return "&lsh_empty"
	case "ai":
		return "&lsh_noInts"
	case "ab":
		return "&lsh_noBools"
	}

	return "&lsh_noStrs"
}

func (k kind) letter() string {
	return "'" + string(k) + "'"
}

// Translate returns the errors of calls to external functions that have no C code.
func Translate(p *bcode.Program) (string, []*ast.ASTError) {
	c := &compiler{
		defined:  map[string]*bcode.FuncDef{},
		literals: map[string]string{},
		globals:  map[string]kind{},
	}

	reachable := bcode.Reachable(p)

	defs := []*bcode.FuncDef{}
	for _, fd := range p.Funcs {
		if fd.Target == "" || fd.Target == "c" {
			c.defined[fd.FullName()] = fd
			if reachable[fd.FullName()] {
				defs = append(defs, fd)
			}
		}
	}

	for _, fd := range defs {
		if fd.Target == "" {
			c.function(head(fd), params(fd), fd.Body, fd.CanFail)
		} else {
			c.external(fd)
		}
	}
	c.function("static bool lsh_main(void)", nil, p.Main, true)

	if len(c.errors) > 0 {
		return "", c.errors
	}

	parts := []string{coreRuntime}
	if c.usesCmd {
		parts = append(parts, cmdRuntime)
	}

	parts = append(parts, "", "// ---- the program", "")
	parts = append(parts, c.literalLines...)
	for _, name := range slices.Sorted(maps.Keys(c.globals)) {
		k := c.globals[name]
		parts = append(parts, "static "+k.decl()+name+" = "+k.zero()+";")
	}
	for _, fd := range defs {
		parts = append(parts, head(fd)+";")
	}
	parts = append(parts, c.lines...)
	parts = append(parts, `
int main(int argc, char **argv) {
  for (int i = 1; i < argc; i++) lsh_arrAdd(&lsh_args, (lsh_val){.s = lsh_text(argv[i])});
  if (lsh_main()) return 0;
  lsh_print(2, "\n", "s", lsh_err);
  return 1;
}`)

	return strings.Join(parts, "\n"), nil
}

func params(fd *bcode.FuncDef) []*bcode.VarValue {
	if len(fd.Body.Commands) > 0 {
		p, isParams := fd.Body.Commands[0].(*bcode.Params)
		if isParams {
			return p.Vars
		}
	}

	return nil
}

func head(fd *bcode.FuncDef) string {
	args := []string{}
	for _, v := range params(fd) {
		args = append(args, kindOf(v.T).decl()+v.Name)
	}
	for i, t := range fd.Returns {
		args = append(args, kindOf(t).decl()+"*L_ret"+strconv.Itoa(i))
	}
	if len(args) == 0 {
		args = append(args, "void")
	}

	result := "void"
	if fd.CanFail {
		result = "bool"
	}

	return "static " + result + " lsh_" + fd.FullName() + "(" + strings.Join(args, ", ") + ")"
}

// external puts the C code of an external function between the head and a return, so like in a
// shell it only has to return when it fails or is done early
func (c *compiler) external(fd *bcode.FuncDef) {
	c.print("")
	c.print(head(fd) + " {")
	for _, cmd := range fd.Body.Commands {
		code, isCode := cmd.(*bcode.Code)
		if isCode {
			c.print(strings.Trim(code.Code, "\n"))
		}
	}
	if fd.CanFail {
		c.print("  return true;")
	}
	c.print("}")
}

// function translates a function. Everything that leaves it jumps to its end, where its
// variables give their references back.
func (c *compiler) function(head string, params []*bcode.VarValue, body *bcode.Block, canFail bool) {
	c.fn = &function{
		kinds:   map[string]kind{},
		params:  map[string]bool{},
		names:   map[string]map[kind]string{},
		moved:   movedTemps(body),
		canFail: canFail,
	}

	outer := c.lines
	c.lines = nil

	// the arguments are borrowed, the function needs references of its own: it can assign to
	// a parameter, and the caller's value can be a global that changes meanwhile
	for _, v := range params {
		name := c.variable(v)
		c.fn.params[name] = true
		if kindOf(v.T).isCounted() {
			c.indented(kindOf(v.T).ops() + "Keep(" + name + ");")
		}
	}

	c.block(body)
	if canFail && !leaves(body) {
		c.indented("L_ok = true;")
	}

	lines := c.lines
	c.lines = append(outer, "", head+" {")

	for _, name := range c.fn.vars {
		if !c.fn.params[name] {
			k := c.fn.kinds[name]
			c.indented(k.decl() + name + " = " + k.zero() + ";")
		}
	}
	for _, name := range c.fn.cmds {
		c.indented("lsh_cmd " + name + " = {0};")
	}
	if canFail {
		c.indented("bool L_ok = false;")
	}

	c.lines = append(c.lines, lines...)

	if c.fn.jumps {
		c.print("done:")
	}
	for _, name := range slices.Backward(c.fn.cmds) {
		c.indented("lsh_cmdStop(&" + name + ");")
	}
	for _, name := range c.fn.vars {
		k := c.fn.kinds[name]
		if k.isCounted() {
			c.indented(k.ops() + "Drop(" + name + ");")
		}
	}
	if canFail {
		c.indented("return L_ok;")
	} else {
		// a label needs a statement after it
		c.indented("return;")
	}
	c.print("}")
}

func leaves(block *bcode.Block) bool {
	if len(block.Commands) == 0 {
		return false
	}

	switch block.Commands[len(block.Commands)-1].(type) {
	case *bcode.Return, *bcode.Fail:
		return true
	}

	return false
}

// variable returns the C name of a variable. bcode keeps variables apart by blocks, so one
// function can have an int x in a block and a string x in another one. They are two locals.
func (c *compiler) variable(v *bcode.VarValue) string {
	k := kindOf(v.T)

	if strings.HasPrefix(v.Name, "G_") {
		c.globals[v.Name] = k
		return v.Name
	}

	names := c.fn.names[v.Name]
	if names == nil {
		names = map[kind]string{}
		c.fn.names[v.Name] = names
	}

	name, has := names[k]
	if !has {
		name = v.Name
		if len(names) > 0 {
			name = strings.Replace(name, "V_", "V"+strconv.Itoa(len(names)+1)+"_", 1)
		}
		names[k] = name
		c.local(name, k)
	}

	return name
}

func (c *compiler) local(name string, k kind) {
	c.fn.vars = append(c.fn.vars, name)
	c.fn.kinds[name] = k
}

// hidden adds a local that isn't in bcode
func (c *compiler) hidden(k kind) string {
	c.fn.next++
	name := "L_h" + strconv.Itoa(c.fn.next)
	c.local(name, k)
	return name
}

// assign gives the variable the value, for a string or array it takes over the reference
func assign(k kind, name, value string) string {
	if k.isCounted() {
		return k.ops() + "Set(&" + name + ", " + value + ");"
	}

	return name + " = " + value + ";"
}

func (c *compiler) block(block *bcode.Block) {
	c.indent++
	defer func() { c.indent-- }()

	for _, cmd := range block.Commands {
		c.command(cmd)
	}
}

func (c *compiler) command(command bcode.Command) {
	switch cmd := command.(type) {
	case *bcode.Assignment:
		value := c.owned(cmd.Value)
		c.print(assign(kindOf(cmd.Var.T), c.variable(cmd.Var), value))

	case *bcode.SetElement:
		index := c.borrowed(cmd.Index)
		c.print("lsh_arrPut(&" + c.variable(cmd.Array) + ", " + index + ", " + c.element(cmd.Value) + ", " + location(cmd.Location) + ");")

	case *bcode.Append:
		target := c.variable(cmd.Target)
		array := cmd.Array.(*bcode.VarValue)
		if array.Name != cmd.Target.Name {
			c.print("lsh_arrSet(&" + target + ", " + c.owned(array) + ");")
		}
		for _, el := range cmd.Elements {
			c.print("lsh_arrAdd(&" + target + ", " + c.element(el) + ");")
		}

	case *bcode.Func:
		c.funcCall(cmd)

	case *bcode.Catch:
		c.print("if (" + c.call(cmd.Call) + ") {")
		c.block(cmd.Then)
		c.print("} else {")
		c.block(cmd.Block)
		c.print("}")

	case *bcode.Fail:
		c.print("lsh_strSet(&lsh_err, " + c.owned(cmd.Message) + ");")
		c.leave()

	case *bcode.If:
		c.print("if (" + c.borrowed(cmd.Condition) + ") {")
		c.block(cmd.Block)
		if cmd.Else != nil {
			c.print("} else {")
			c.block(cmd.Else)
		}
		c.print("}")

	case *bcode.While:
		c.print("for (;;) {")
		c.fn.loops++
		if cmd.Condition != nil {
			c.block(cmd.Check)
			c.indented("if (!" + c.borrowed(cmd.Condition) + ") break;")
		}
		c.block(cmd.Block)
		c.fn.loops--
		c.print("}")

	case *bcode.ForEach:
		c.forEach(cmd)

	case *bcode.Break:
		c.stopForJump()
		c.print("break;")

	case *bcode.Continue:
		c.stopForJump()
		c.print("continue;")

	case *bcode.Return:
		for i, v := range cmd.Values {
			ret := "L_ret" + strconv.Itoa(i)
			if k := kindOf(v.T); k.isCounted() {
				c.print(k.ops() + "Set(" + ret + ", " + c.owned(v) + ");")
			} else {
				c.print("*" + ret + " = " + c.borrowed(v) + ";")
			}
		}
		if c.fn.canFail {
			c.print("L_ok = true;")
		}
		c.leave()

	case *bcode.Cmd:
		c.cmd(cmd)

	case *bcode.ReadLines:
		c.print("while (lsh_cmdLine(&" + c.pipeCmd(cmd.Pipe) + ", &" + c.variable(cmd.Line) + ")) {")
		c.fn.loops++
		c.block(cmd.Block)
		c.fn.loops--
		c.print("}")

	case *bcode.Params:
		// the head of the function has them

	default:
		panic(fmt.Sprintf("no valid statement in c transpiler %T", command))
	}
}

// leave jumps to the end of the function, it stops the active cmds
func (c *compiler) leave() {
	c.fn.jumps = true
	c.print("goto done;")
}

// forEach holds a reference to the array, so the body can change the variable and the loop
// still goes over the old elements
func (c *compiler) forEach(cmd *bcode.ForEach) {
	k := kindOf(cmd.Array.T)
	array := c.hidden(k)
	c.print("lsh_arrSet(&" + array + ", " + c.owned(cmd.Array) + ");")

	i := "L_i" + strconv.Itoa(c.fn.next)
	c.print("for (int64_t " + i + " = 0; " + i + " < " + array + "->len; " + i + "++) {")
	c.indented(assign(k.element(), c.variable(cmd.Element), elementOf(k, array+"->v["+i+"]")))
	c.fn.loops++
	c.block(cmd.Block)
	c.fn.loops--
	c.print("}")

	c.print("lsh_arrSet(&" + array + ", " + k.zero() + ");")
}

// elementOf is a new reference to an element of an array of kind k
func elementOf(k kind, val string) string {
	if k.element() == "s" {
		return "lsh_strKeep(" + val + ".s)"
	}

	return val + ".i"
}

// element is an array element with a reference of its own
func (c *compiler) element(a bcode.Atom) string {
	if kindOf(a.Type()) == "s" {
		return "(lsh_val){.s = " + c.owned(a) + "}"
	}

	return "(lsh_val){.i = " + c.borrowed(a) + "}"
}

func (c *compiler) funcCall(f *bcode.Func) {
	if f.Namespace == "" {
		fd, end := "1", `""`
		switch f.Name {
		case "eprint", "eprintln":
			fd = "2"
		}
		switch f.Name {
		case "println", "eprintln":
			end = `"\n"`
		}
		switch f.Name {
		case "print", "println", "eprint", "eprintln":
			c.print("lsh_print(" + fd + ", " + end + ", " + c.values(f.Parameters) + ");")
			return
		}
	}

	call := c.call(f)
	if !f.Try {
		c.print(call + ";")
		return
	}

	// lsh_err still has the message of the failed call
	c.fn.jumps = true
	c.print("if (!" + call + ") goto done;")
}

// values are arguments of any basic type, the string in front of them has their kinds
func (c *compiler) values(vals []bcode.Value) string {
	kinds := ""
	args := []string{}
	for _, v := range vals {
		kinds += string(kindOf(v.Type()))
		args = append(args, c.borrowed(v))
	}

	return strings.Join(append([]string{quote(kinds)}, args...), ", ")
}

func (c *compiler) call(f *bcode.Func) string {
	args := []string{}
	for _, p := range f.Parameters {
		args = append(args, c.borrowed(p))
	}
	for _, r := range f.Return {
		args = append(args, "&"+c.variable(r))
	}

	name := "lsh_" + f.FullName()
	if f.Namespace != "" && c.defined[f.FullName()] == nil {
		c.errors = append(c.errors, &ast.ASTError{Location: f.Location, Message: fmt.Sprintf("function %v has no c definition", f.Name)})
	}

	return name + "(" + strings.Join(args, ", ") + ")"
}

// borrowed is an expression for the value of an operand. For a string or array, the variable
// that it stands for keeps the reference.
func (c *compiler) borrowed(a bcode.Atom) string {
	switch at := a.(type) {
	case *bcode.VarValue:
		return c.variable(at)

	case *bcode.NumberValue:
		return "INT64_C(" + strconv.Itoa(at.Value) + ")"

	case *bcode.BoolValue:
		return strconv.FormatBool(at.Value)

	case *bcode.StringValue:
		return c.literal(at.Value)

	case *bcode.ErrorValue:
		return "lsh_err"

	case *bcode.EnvVarValue:
		name := c.hidden("s")
		c.print("lsh_strSet(&" + name + ", lsh_env(" + quote(at.Name) + "));")
		return name
	}

	panic(fmt.Sprintf("no valid operand %T", a))
}

// owned is an expression for a value that comes with a reference, whoever gets it has to give
// it back
func (c *compiler) owned(a bcode.Atom) string {
	binary := func(name string, left, right bcode.Value, more ...string) string {
		return name + "(" + strings.Join(append([]string{c.borrowed(left), c.borrowed(right)}, more...), ", ") + ")"
	}
	compare := func(op string, left, right bcode.Value) string {
		return c.borrowed(left) + " " + op + " " + c.borrowed(right)
	}

	switch at := a.(type) {
	case *bcode.VarValue:
		k := kindOf(at.T)
		switch {
		case !k.isCounted():
			return c.variable(at)
		case c.fn.moved[at.Name]:
			return k.ops() + "Take(&" + c.variable(at) + ")"
		}
		return k.ops() + "Keep(" + c.variable(at) + ")"

	case *bcode.NumberValue, *bcode.BoolValue, *bcode.StringValue:
		// literals aren't counted
		return c.borrowed(at)

	case *bcode.ErrorValue:
		return "lsh_strKeep(lsh_err)"

	case *bcode.EnvVarValue:
		return "lsh_env(" + quote(at.Name) + ")"

	case *bcode.ArgsValue:
		return "lsh_arrKeep(lsh_args)"

	case *bcode.ArrayValue:
		return c.array(at)

	case *bcode.Add:
		if kindOf(at.Left.Type()) == "s" {
			return "lsh_concat(" + c.values([]bcode.Value{at.Left, at.Right}) + ")"
		}
		return binary("lsh_add", at.Left, at.Right)

	case *bcode.Sub:
		return binary("lsh_sub", at.Left, at.Right)

	case *bcode.Minus:
		return "lsh_sub(0, " + c.borrowed(at.Expression) + ")"

	case *bcode.Mul:
		return binary("lsh_mul", at.Left, at.Right)

	case *bcode.Div:
		return binary("lsh_div", at.Left, at.Right, location(at.Location))

	case *bcode.Mod:
		return binary("lsh_mod", at.Left, at.Right, location(at.Location))

	case *bcode.Equal:
		if kindOf(at.Left.Type()) == "s" {
			return binary("lsh_strEqual", at.Left, at.Right)
		}
		return compare("==", at.Left, at.Right)

	case *bcode.NotEqual:
		if kindOf(at.Left.Type()) == "s" {
			return "!" + binary("lsh_strEqual", at.Left, at.Right)
		}
		return compare("!=", at.Left, at.Right)

	case *bcode.LessThan:
		return compare("<", at.Left, at.Right)

	case *bcode.LessThanEqual:
		return compare("<=", at.Left, at.Right)

	case *bcode.GreaterThan:
		return compare(">", at.Left, at.Right)

	case *bcode.GreaterThanEqual:
		return compare(">=", at.Left, at.Right)

	case *bcode.Not:
		return "!" + c.borrowed(at.Expression)

	case *bcode.Len:
		if at.Parameter.T.IsArray() {
			return c.variable(at.Parameter) + "->len"
		}
		return "lsh_strLen(" + c.variable(at.Parameter) + ")"

	case *bcode.Index:
		args := "(" + c.variable(at.Value) + ", " + c.borrowed(at.Position) + ", " + location(at.Location) + ")"
		if at.Value.T.IsArray() {
			return elementOf(kindOf(at.Value.T), "lsh_arrIndex"+args)
		}
		return "lsh_strIndex" + args

	case *bcode.Slice:
		args := []string{c.variable(at.Value), c.borrowed(at.From), c.borrowed(at.To), location(at.Location)}
		return kindOf(at.Value.T).ops() + "Slice(" + strings.Join(args, ", ") + ")"

	case *bcode.Chars:
		return "lsh_strChars(" + c.variable(at.Value) + ")"

	case *bcode.Convert:
		return c.convert(at)
	}

	panic(fmt.Sprintf("no valid atom %T", a))
}

func (c *compiler) array(a *bcode.ArrayValue) string {
	k := kindOf(a.Type())
	if len(a.Values) == 0 {
		return k.zero()
	}

	elements := common.Map(a.Values, c.element)

	return "lsh_arrOf(" + k.element().letter() + ", " + strconv.Itoa(len(elements)) + ", (lsh_val[]){" + strings.Join(elements, ", ") + "})"
}

func (c *compiler) convert(at *bcode.Convert) string {
	from, to := kindOf(at.Value.T), kindOf(at.To)
	value := c.variable(at.Value)

	switch {
	case from.isArray() && to.isArray():
		return "lsh_arrStrs(" + value + ")"
	case from.isArray():
		return "lsh_arrText(" + value + ")"
	}

	return toStr(from, value)
}

func toStr(from kind, value string) string {
	if from == "i" {
		return "lsh_intStr(" + value + ")"
	}

	return "lsh_boolStr(" + value + ")"
}

// literal returns the variable of a string literal, equal ones share it
func (c *compiler) literal(s string) string {
	if s == "" {
		return "&lsh_empty"
	}

	name, has := c.literals[s]
	if !has {
		name = "&L_s" + strconv.Itoa(len(c.literals)+1)
		c.literals[s] = name
		c.literalLines = append(c.literalLines, "static lsh_str "+name[1:]+" = {LSH_STATIC, "+strconv.Itoa(len(s))+", -1, "+quote(s)+"};")
	}

	return name
}

// quote returns a C string literal. The octal escapes always have three digits, so a digit
// after one can't become part of it. A ? could start a trigraph.
func quote(s string) string {
	b := &strings.Builder{}
	b.WriteByte('"')
	for i := range len(s) {
		switch ch := s[i]; {
		case ch == '\n':
			b.WriteString(`\n`)
		case ch == '"' || ch == '\\' || ch == '?':
			b.WriteString(`\` + string(ch))
		case ch < ' ' || ch > '~':
			fmt.Fprintf(b, `\%03o`, ch)
		default:
			b.WriteByte(ch)
		}
	}
	b.WriteByte('"')

	return b.String()
}

func location(l *common.Location) string {
	return quote(l.String())
}

func (c *compiler) print(line string) {
	c.lines = append(c.lines, strings.Repeat("  ", c.indent)+line)
}

// indented prints a line of the block that starts or ends here
func (c *compiler) indented(line string) {
	c.indent++
	c.print(line)
	c.indent--
}
