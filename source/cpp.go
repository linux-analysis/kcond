package source

import (
	"cmp"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/linux-analysis/kcond"
)

// knownMacros are macros whose definedness is fixed when compiling kernel
// code.
var knownMacros = map[string]bool{
	"__KERNEL__":   true,
	"__CHECKER__":  false,
	"__GENKSYMS__": false,
	"__cplusplus":  false,
}

// Code tells how a file is compiled, which decides some of the macros the
// compiler and Kbuild define in it.
type Code struct {
	// Kernel is set for a source compiled only into the kernel, at the
	// configuration's word size, so that arch macros follow Kconfig (see
	// ParseIf).
	Kernel bool
	// Assembly tells whether __ASSEMBLY__ is defined: True in assembly
	// files, which Kbuild compiles with -D__ASSEMBLY__, False in C, and
	// Unknown in headers, which both include.
	Assembly kcond.Tri
	// Rust is set for a Rust source, whose regions are its #[cfg]
	// attributes rather than preprocessor directives.
	Rust bool
	// KeepAssembly leaves AssemblyAtom in the conditions of a header's
	// lines, for a caller that follows the C and the assembly units
	// including it apart (see Lines).
	KeepAssembly bool
}

// AssemblyAtom stands for __ASSEMBLY__ where it is unknown (see Code).
const AssemblyAtom = "defined(__ASSEMBLY__)"

// I386Atom and Long32Atom stand, outside kernel code, for a line that an
// x86-64 configuration compiles as 16- or 32-bit code, where __i386__ is
// defined and a long has 32 bits (see macro and bitsPerLong).
const (
	I386Atom   = "defined(__i386__)"
	Long32Atom = "BITS_PER_LONG == 32"
)

// assemblyMacro reports whether name is defined exactly in assembly files:
// __ASSEMBLY__, or __ASSEMBLER__, which the compiler defines for them.
func assemblyMacro(name string) bool { return name == "__ASSEMBLY__" || name == "__ASSEMBLER__" }

// archMacros are macros the compiler or an arch Makefile defines exactly
// when a Kconfig symbol is set, in kernel code: __x86_64__ and __i386__
// come with the x86 word size, -D__arch_um__ with user-mode Linux, and the
// others with their architecture.
// shortcut: the other architectures' follow their symbol in any code,
// though arm64 and powerpc64 compile a 32-bit vDSO with __arm__ and
// without __powerpc64__; give them an atom as __i386__ has (see macro) if
// a line under one of them matters there.
var archMacros = map[string]string{"__x86_64__": "CONFIG_X86_64", "__i386__": "CONFIG_X86_32", "__arch_um__": "CONFIG_UML",
	"__aarch64__": "CONFIG_ARM64", "__arm__": "CONFIG_ARM", "__powerpc__": "CONFIG_PPC", "__powerpc64__": "CONFIG_PPC64",
	"__s390__": "CONFIG_S390", "__s390x__": "CONFIG_S390", "__riscv": "CONFIG_RISCV", "__loongarch__": "CONFIG_LOONGARCH",
	"__sparc__": "CONFIG_SPARC", "__arch64__": "CONFIG_SPARC64", "__mips__": "CONFIG_MIPS"}

// comparisons maps a C comparison operator to the results of cmp.Compare
// for which it holds.
var comparisons = map[string][]int{"==": {0}, "!=": {-1, 1}, "<": {-1}, "<=": {-1, 0}, ">": {1}, ">=": {0, 1}}

// maxDefinition bounds the text of a macro's tracked definition (see
// Lines). A file that redefines a macro under tests of itself, as arm's
// glue-proc.h does CPU_NAME once per CPU, would double it with each one.
const maxDefinition = 4096

// Lines returns the preprocessor condition of every line of a C source:
// lines[i] is the condition under which line i+1 is compiled. #if, #elif
// and #else lines get the condition of the branch they open, so that a
// change wrapping code in #ifdef CONFIG_X reads as one to CONFIG_X; #endif
// gets that of the branch it closes; other directives that of their region.
// Conditions that ParseIf rejects become opaque atoms; unbalanced directives are an
// error. An include guard (an #ifndef X or #if !defined(X), alone or
// ORed with more, directly followed by #define X whose #endif ends the
// file, whatever comes before it; see IncludeGuard) adds no condition. A macro the file itself #defines or #undefs is known after
// that, where it would otherwise be an opaque atom: defined there, or not,
// under the condition of the directive's line, and in a C or assembly
// source undefined before the first #include, as nothing else could have
// defined it (qspinlock.c tests the macro it defines before including
// itself again), though in a header the file including it may have (as
// for CREATE_TRACE_POINTS in define_trace.h), unless the header defines
// it right after testing it, as a guard; an #include may define it
// again; a definition past maxDefinition reads as the atom again. One
// the file defines as an integer literal outside any #if has that value in
// later comparisons, until the file undefines it or defines it again under
// an #if: after #define N 2, #if N > 1 holds. code tells how the file is
// compiled; a header is compiled into C and assembly
// units alike, so its lines count where either compiles them, unless
// code.KeepAssembly.
func Lines(src []byte, code Code) ([]*kcond.Expr, error) {
	conds, _, err := cppLines(src, code, false)
	return conds, err
}

// Macros are the macros a file has #defined or #undefined before a line:
// the condition under which each is defined there, and the value of each
// it last defined as an integer outside any #if.
type Macros struct {
	Defined map[string]*kcond.Expr
	Values  map[string]uint64
}

// LinesDefs is Lines with, at the index of each #include line, the macros
// the file has #defined or #undefined before the directive; nil at other
// lines and where the file has done neither.
func LinesDefs(src []byte, code Code) ([]*kcond.Expr, []*Macros, error) {
	return cppLines(src, code, true)
}

// Resolve returns atom, an operand Lines left opaque, read where the macros
// of m.Values have those values; ok is false when it names none of them.
func (m *Macros) Resolve(atom string, code Code) (e *kcond.Expr, ok bool) {
	toks, err := lexIf(atom)
	if m == nil || err != nil || !slices.ContainsFunc(toks, func(t string) bool { _, ok := m.Values[t]; return ok }) {
		return nil, false
	}
	if e, err = parseIf(atom, code, nil, m.Values); err != nil {
		return nil, false
	}
	return e, true
}

func cppLines(src []byte, code Code, keepDefs bool) ([]*kcond.Expr, []*Macros, error) {
	lines := strings.Split(string(src), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	defs := map[string]*kcond.Expr{} // the macros the file defines or undefines
	test := ""                       // the #if or #ifndef directive just before
	for inComment, i := false, 0; i < len(lines); i++ {
		var text string
		text, inComment = StripComments(lines[i], inComment)
		if d, ok := strings.CutPrefix(strings.TrimSpace(text), "#"); ok {
			name, rest := splitDirective(d)
			if id := firstIdent(rest); name == "define" && fileMacro(id) {
				// In a header only a guard: defined right after its test.
				if toks, _ := lexIf(test); code.Assembly != kcond.Unknown || slices.Contains(toks, id) {
					defs[id] = kcond.Const(false)
				}
			}
			test = ""
			if name == "if" || name == "ifndef" {
				test = rest
			}
		}
	}
	type frame struct {
		prev    []*kcond.Expr // conditions of the earlier branches
		cur     *kcond.Expr
		sawElse bool
	}
	conds := make([]*kcond.Expr, len(lines))
	var kept []*Macros
	if keepDefs {
		kept = make([]*Macros, len(lines))
	}
	vals := map[string]uint64{} // the macros the file defines as an integer, outside any #if
	var stack []frame
	// levels[k] is the condition inside the outermost k frames.
	levels := []*kcond.Expr{kcond.Const(true)}
	update := func() {
		levels = levels[:1]
		for _, f := range stack {
			terms := []*kcond.Expr{levels[len(levels)-1], f.cur}
			for _, p := range f.prev {
				terms = append(terms, kcond.Not(p))
			}
			levels = append(levels, kcond.And(terms...))
		}
	}
	setConds := func(from, to int, c *kcond.Expr) {
		for j := from; j <= to; j++ {
			conds[j] = c
		}
	}
	inComment, guardAt, guard, guardLine := false, IncludeGuard(lines), "", 0
	track := func(id string, e *kcond.Expr) {
		if e.Len() > maxDefinition {
			delete(defs, id)
		} else {
			defs[id] = e
		}
	}
	for i := 0; i < len(lines); i++ {
		conds[i] = levels[len(stack)]
		var text string
		text, inComment = StripComments(lines[i], inComment)
		d, ok := strings.CutPrefix(strings.TrimSpace(text), "#")
		if !ok {
			continue
		}
		start := i
		for strings.HasSuffix(strings.TrimRight(lines[i], " \t\r"), "\\") && i+1 < len(lines) {
			d = strings.TrimSuffix(strings.TrimRight(d, " \t\r"), "\\")
			i++
			conds[i] = levels[len(stack)]
			text, inComment = StripComments(lines[i], inComment)
			d += " " + text
		}
		name, rest := splitDirective(d)
		errorf := func(format string, args ...any) error {
			return fmt.Errorf("kcond: line %d: #%s: %s", i+1, name, fmt.Sprintf(format, args...))
		}
		if name != "define" {
			guard = ""
		}
		opens := false // the line opens a branch and gets its condition
		switch name {
		case "if", "ifdef", "ifndef":
			c, err := directiveCond(name, rest, code, defs, vals)
			if err != nil {
				return nil, nil, errorf("%v", err)
			}
			if start == guardAt {
				guard, guardLine = guardMacro(name, rest), start
			}
			stack = append(stack, frame{cur: c})
			opens = true
		case "elif", "elifdef", "elifndef", "else":
			if len(stack) == 0 {
				return nil, nil, errorf("no matching #if")
			}
			top := &stack[len(stack)-1]
			if top.sawElse {
				return nil, nil, errorf("after #else")
			}
			c := kcond.Const(true)
			if name == "else" {
				top.sawElse = true
			} else {
				var err error
				if c, err = directiveCond(strings.TrimPrefix(name, "el"), rest, code, defs, vals); err != nil {
					return nil, nil, errorf("%v", err)
				}
			}
			top.prev = append(top.prev, top.cur)
			top.cur = c
			opens = true
		case "endif":
			if len(stack) == 0 {
				return nil, nil, errorf("no matching #if")
			}
			stack = stack[:len(stack)-1]
		case "define", "undef":
			id := firstIdent(rest)
			if name == "define" && guard != "" && id == guard {
				stack[len(stack)-1].cur = kcond.Const(true)
				update()
				setConds(guardLine, i, levels[len(stack)])
			} else if fileMacro(id) {
				level, prev := levels[len(stack)], macroDefs(id, code, defs)
				if name == "define" {
					track(id, kcond.Or(level, prev))
				} else {
					track(id, kcond.And(kcond.Not(level), prev))
				}
				if v, ok := intDefinition(rest, id); ok && name == "define" && level.IsConst(true) {
					vals[id] = v
				} else {
					delete(vals, id)
				}
			}
			guard = ""
		case "include":
			if keepDefs && len(defs) > 0 {
				kept[start] = &Macros{maps.Clone(defs), maps.Clone(vals)} // what the included file starts with
			}
			for id, e := range defs {
				track(id, kcond.Or(e, kcond.And(levels[len(stack)], macro(id, code))))
			}
		}
		update()
		if opens {
			setConds(start, i, levels[len(stack)])
		}
	}
	if len(stack) > 0 {
		return nil, nil, fmt.Errorf("kcond: %d unterminated #if", len(stack))
	}
	if code.Assembly == kcond.Unknown && !code.KeepAssembly {
		either := map[*kcond.Expr]*kcond.Expr{}
		for i, c := range conds {
			e, ok := either[c]
			if !ok {
				e = EitherUnit(c)
				either[c] = e
			}
			conds[i] = e
		}
	}
	return conds, kept, nil
}

// IncludeGuard returns the index in lines, those of a file, of the test
// that may open its include guard (see GuardMacro): the one outside any #if
// whose #endif is the file's last line of code; -1 when there is none. It
// opens the guard when the next directive #defines its macro (see Lines).
func IncludeGuard(lines []string) int {
	at, end, last, depth := -1, -1, -1, 0
	for inComment, i := false, 0; i < len(lines); i++ {
		var text string
		text, inComment = StripComments(lines[i], inComment)
		t := strings.TrimSpace(text)
		if t == "" {
			continue
		}
		last = i
		d, ok := strings.CutPrefix(t, "#")
		if !ok {
			continue
		}
		switch name, rest := splitDirective(d); name {
		case "if", "ifdef", "ifndef":
			if depth == 0 {
				at, end = -1, -1
				if guardMacro(name, rest) != "" {
					at = i
				}
			}
			depth++
		case "endif":
			if depth--; depth == 0 {
				end = i
			}
		}
	}
	if end != last {
		return -1
	}
	return at
}

// GuardMacro returns X when line is a directive an include guard opens
// with (see IncludeGuard), comments aside; "" otherwise.
func GuardMacro(line string) string {
	text, _ := StripComments(line, false)
	d, ok := strings.CutPrefix(strings.TrimSpace(text), "#")
	if !ok {
		return ""
	}
	return guardMacro(splitDirective(d))
}

// guardMacro returns X when the directive name with rest is a test an
// include guard opens with: #ifndef X, #if !defined(X) or #if !defined X,
// the last two alone or ORed with more, as a trace header's
// || defined(TRACE_HEADER_MULTI_READ); "" otherwise.
func guardMacro(name, rest string) string {
	toks, _ := lexIf(rest)
	if name == "if" {
		if len(toks) >= 5 && toks[2] == "(" && toks[4] == ")" {
			toks = slices.Concat(toks[:2], toks[3:4], toks[5:])
		}
		// The first read enters the block where X is undefined, whatever
		// the rest; a ?: would take the whole OR as its condition.
		if len(toks) > 3 && toks[3] == "||" && !slices.Contains(toks, "?") {
			toks = toks[:3]
		}
		if len(toks) != 3 || toks[0] != "!" || toks[1] != "defined" {
			return ""
		}
		toks = toks[2:]
	} else if name != "ifndef" {
		return ""
	}
	if len(toks) != 1 || firstIdent(toks[0]) != toks[0] || toks[0][0] >= '0' && toks[0][0] <= '9' {
		return ""
	}
	return toks[0]
}

// EitherUnit is the condition c of a header's line where a C or an
// assembly unit compiles it, whichever: c with AssemblyAtom ORed away.
func EitherUnit(c *kcond.Expr) *kcond.Expr {
	if !slices.Contains(c.Opaque(), AssemblyAtom) {
		return c
	}
	return kcond.Or(kcond.With(c, AssemblyAtom, true), kcond.With(c, AssemblyAtom, false))
}

// splitDirective splits the text after # into the directive name and the
// rest.
func splitDirective(d string) (name, rest string) {
	d = strings.TrimSpace(d)
	name = firstIdent(d)
	return name, strings.TrimSpace(d[len(name):])
}

func firstIdent(s string) string {
	n := 0
	for n < len(s) && isIdentByte(s[n]) {
		n++
	}
	return s[:n]
}

// directiveCond returns the condition of an #if, #ifdef or #ifndef line;
// defs are the macros the file defined or undefined before it, and vals
// the values of those it defined as an integer.
func directiveCond(name, rest string, code Code, defs map[string]*kcond.Expr, vals map[string]uint64) (*kcond.Expr, error) {
	if name == "if" {
		if rest == "" {
			return nil, fmt.Errorf("missing condition")
		}
		e, err := parseIf(rest, code, defs, vals)
		if err != nil {
			return kcond.Var(strings.Join(strings.Fields(rest), " "), kcond.Enabled), nil
		}
		return e, nil
	}
	id := firstIdent(rest)
	if id == "" || id[0] >= '0' && id[0] <= '9' {
		return nil, fmt.Errorf("missing macro name")
	}
	if name == "ifndef" {
		return kcond.Not(macroDefs(id, code, defs)), nil
	}
	return macroDefs(id, code, defs), nil
}

// fileMacro reports whether the definition of the macro name, done or
// undone by the file itself, is worth tracking: one that is neither a
// Kconfig symbol nor a macro with a fixed or Kconfig meaning, which would
// otherwise be an opaque atom.
func fileMacro(name string) bool {
	_, known := knownMacros[name]
	_, arch := archMacros[name]
	return name != "" && !known && !arch && !assemblyMacro(name) && !kcond.IsSymbol(name)
}

// macroDefs is macro, with the definitions of the file's own macros.
func macroDefs(name string, code Code, defs map[string]*kcond.Expr) *kcond.Expr {
	if e, ok := defs[name]; ok {
		return e
	}
	return macro(name, code)
}

// StripComments replaces the comments in line with spaces. inComment tells
// whether line starts inside a block comment; the result tells whether the
// next line does. String and character literals end at the end of the
// line.
func StripComments(line string, inComment bool) (string, bool) {
	if !inComment && !strings.Contains(line, "/*") && !strings.Contains(line, "//") {
		return line, false // nothing to strip, most lines
	}
	var b strings.Builder
	var quote byte
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case inComment:
			if c == '*' && i+1 < len(line) && line[i+1] == '/' {
				inComment = false
				i++
				b.WriteByte(' ')
			}
		case quote != 0:
			b.WriteByte(c)
			if c == '\\' && i+1 < len(line) {
				i++
				b.WriteByte(line[i])
			} else if c == quote {
				quote = 0
			}
		case c == '/' && i+1 < len(line) && line[i+1] == '*':
			inComment = true
			i++
		case c == '/' && i+1 < len(line) && line[i+1] == '/':
			return b.String(), false
		default:
			if c == '"' || c == '\'' {
				quote = c
			}
			b.WriteByte(c)
		}
	}
	return b.String(), inComment
}

// ParseIf converts a C preprocessor #if expression. defined(), IS_ENABLED(),
// IS_BUILTIN(), IS_MODULE(), IS_REACHABLE() (X=y, or X=m with MODULE
// defined), config_enabled() (IS_BUILTIN before v4.9) and bare CONFIG_
// symbols map to tristate variables; a CONFIG_X_MODULE macro means X=m.
// Integer literals are constants, and so are comparisons of them. Arch
// macros such as __i386__ and comparisons of BITS_PER_LONG with an integer
// map to the Kconfig symbols they follow, and __ASSEMBLY__ to what code
// tells of the file (see Code and macro). Any other operand, such as a
// comparison of a macro or arithmetic, becomes an opaque atom named by its
// space-separated tokens.
func ParseIf(s string, code Code) (*kcond.Expr, error) { return parseIf(s, code, nil, nil) }

// parseIf is ParseIf with defs, the definitions of the macros the file
// defines or undefines before the line, and vals, the values of those it
// defines as an integer: a comparison of such macros and integer literals
// holds or not.
func parseIf(s string, code Code, defs map[string]*kcond.Expr, vals map[string]uint64) (*kcond.Expr, error) {
	toks, err := lexIf(s)
	if err != nil {
		return nil, err
	}
	p := &cparser{toks: toks, code: code, defs: defs, vals: vals}
	n, err := p.ternary()
	if err != nil {
		return nil, err
	}
	if p.pos < len(toks) {
		return nil, fmt.Errorf("kcond: parse %q: unexpected %q", s, toks[p.pos])
	}
	return p.conv(n), nil
}

var cOps = []string{"||", "&&", "==", "!=", "<=", ">=", "<<", ">>",
	"!", "(", ")", ",", "<", ">", "+", "-", "*", "/", "%", "&", "|", "^", "~", "?", ":"}

func lexIf(s string) ([]string, error) {
	var toks []string
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			i++
		case isIdentByte(c):
			j := i
			for j < len(s) && isIdentByte(s[j]) {
				j++
			}
			toks = append(toks, s[i:j])
			i = j
		case c == '\'':
			j := i + 1
			for j < len(s) && s[j] != '\'' {
				if s[j] == '\\' {
					j++
				}
				j++
			}
			if j >= len(s) {
				return nil, fmt.Errorf("kcond: parse %q: unterminated character literal", s)
			}
			toks = append(toks, s[i:j+1])
			i = j + 1
		default:
			op := ""
			for _, o := range cOps {
				if strings.HasPrefix(s[i:], o) {
					op = o
					break
				}
			}
			if op == "" {
				return nil, fmt.Errorf("kcond: parse %q: unexpected %q", s, c)
			}
			toks = append(toks, op)
			i += len(op)
		}
	}
	if len(toks) == 0 {
		return nil, fmt.Errorf("kcond: parse %q: empty expression", s)
	}
	return toks, nil
}

// cnode is a parsed #if operand spanning toks[lo:hi].
type cnode struct {
	kind   string // "||", "&&", "!", "()", "defined", "call", "id", "num", "other"
	name   string
	kids   []*cnode
	lo, hi int
}

type cparser struct {
	toks []string
	pos  int
	code Code
	defs map[string]*kcond.Expr
	vals map[string]uint64
}

func (p *cparser) peek() string {
	if p.pos < len(p.toks) {
		return p.toks[p.pos]
	}
	return ""
}

func (p *cparser) expect(tok string) error {
	if p.peek() != tok {
		return fmt.Errorf("kcond: parse %q: expected %q", strings.Join(p.toks, " "), tok)
	}
	p.pos++
	return nil
}

func (p *cparser) ternary() (*cnode, error) {
	lo := p.pos
	c, err := p.binary(0)
	if err != nil || p.peek() != "?" {
		return c, err
	}
	p.pos++
	if _, err := p.ternary(); err != nil {
		return nil, err
	}
	if err := p.expect(":"); err != nil {
		return nil, err
	}
	if _, err := p.ternary(); err != nil {
		return nil, err
	}
	return &cnode{kind: "other", lo: lo, hi: p.pos}, nil
}

// cLevels lists the binary operators by increasing precedence.
var cLevels = [][]string{{"||"}, {"&&"}, {"|"}, {"^"}, {"&"}, {"==", "!="},
	{"<", ">", "<=", ">="}, {"<<", ">>"}, {"+", "-"}, {"*", "/", "%"}}

func (p *cparser) binary(level int) (*cnode, error) {
	if level == len(cLevels) {
		return p.unary()
	}
	lo := p.pos
	n, err := p.binary(level + 1)
	if err != nil {
		return nil, err
	}
	for slices.Contains(cLevels[level], p.peek()) {
		op := p.peek()
		p.pos++
		r, err := p.binary(level + 1)
		if err != nil {
			return nil, err
		}
		kind := "other"
		if op == "||" || op == "&&" {
			kind = op
		}
		n = &cnode{kind: kind, kids: []*cnode{n, r}, lo: lo, hi: p.pos}
	}
	return n, nil
}

func (p *cparser) unary() (*cnode, error) {
	lo := p.pos
	switch tok := p.peek(); tok {
	case "!", "~", "-", "+":
		p.pos++
		n, err := p.unary()
		if err != nil {
			return nil, err
		}
		kind := "other"
		if tok == "!" {
			kind = "!"
		}
		return &cnode{kind: kind, kids: []*cnode{n}, lo: lo, hi: p.pos}, nil
	case "(":
		p.pos++
		n, err := p.ternary()
		if err != nil {
			return nil, err
		}
		if err := p.expect(")"); err != nil {
			return nil, err
		}
		return &cnode{kind: "()", kids: []*cnode{n}, lo: lo, hi: p.pos}, nil
	case "":
		return nil, fmt.Errorf("kcond: parse %q: expected an operand", strings.Join(p.toks, " "))
	}
	tok := p.peek()
	p.pos++
	switch {
	case tok == "defined":
		paren := p.peek() == "("
		if paren {
			p.pos++
		}
		id := p.peek()
		if id == "" || !isIdentByte(id[0]) {
			return nil, fmt.Errorf("kcond: parse %q: defined needs a macro name", strings.Join(p.toks, " "))
		}
		p.pos++
		if paren {
			if err := p.expect(")"); err != nil {
				return nil, err
			}
		}
		return &cnode{kind: "defined", name: id, lo: lo, hi: p.pos}, nil
	case tok[0] >= '0' && tok[0] <= '9':
		return &cnode{kind: "num", name: tok, lo: lo, hi: p.pos}, nil
	case tok[0] == '\'':
		return &cnode{kind: "other", lo: lo, hi: p.pos}, nil
	case !isIdentByte(tok[0]):
		return nil, fmt.Errorf("kcond: parse %q: unexpected %q", strings.Join(p.toks, " "), tok)
	}
	if p.peek() != "(" {
		return &cnode{kind: "id", name: tok, lo: lo, hi: p.pos}, nil
	}
	p.pos++
	var args []*cnode
	for p.peek() != ")" {
		a, err := p.ternary()
		if err != nil {
			return nil, err
		}
		args = append(args, a)
		if p.peek() != "," {
			break
		}
		p.pos++
	}
	if err := p.expect(")"); err != nil {
		return nil, err
	}
	return &cnode{kind: "call", name: tok, kids: args, lo: lo, hi: p.pos}, nil
}

func (p *cparser) conv(n *cnode) *kcond.Expr {
	if v, ok := p.intOf(n); ok {
		return kcond.Const(v != 0)
	}
	switch n.kind {
	case "||":
		return kcond.Or(p.conv(n.kids[0]), p.conv(n.kids[1]))
	case "&&":
		return kcond.And(p.conv(n.kids[0]), p.conv(n.kids[1]))
	case "!":
		return kcond.Not(p.conv(n.kids[0]))
	case "()":
		return p.conv(n.kids[0])
	case "defined":
		return macroDefs(n.name, p.code, p.defs)
	case "id":
		if kcond.IsSymbol(n.name) {
			return defined(n.name)
		}
	case "call":
		if len(n.kids) == 1 && n.kids[0].kind == "id" && kcond.IsSymbol(n.kids[0].name) {
			if e, ok := macroCall(n.name, n.kids[0].name); ok {
				return e
			}
		}
	case "other":
		if e, ok := p.bitsPerLong(n); ok {
			return e
		}
		if e, ok := p.pageSize(n); ok {
			return e
		}
		if e, ok := p.compare(n); ok {
			return e
		}
	}
	return kcond.Var(strings.Join(p.toks[n.lo:n.hi], " "), kcond.Enabled)
}

// compare converts a comparison of integers: literals, and macros the file
// has defined as one.
func (p *cparser) compare(n *cnode) (*kcond.Expr, bool) {
	if len(n.kids) != 2 {
		return nil, false
	}
	results, ok := comparisons[p.toks[n.kids[0].hi]]
	a, aok := p.intOf(n.kids[0])
	b, bok := p.intOf(n.kids[1])
	if !ok || !aok || !bok {
		return nil, false
	}
	return kcond.Const(slices.Contains(results, cmp.Compare(a, b))), true
}

// intOf returns the value of an integer operand.
func (p *cparser) intOf(n *cnode) (uint64, bool) {
	switch n.kind {
	case "num":
		v, err := cInt(n.name)
		return v, err == nil
	case "id":
		v, ok := p.vals[n.name]
		return v, ok
	case "()":
		return p.intOf(n.kids[0])
	}
	return 0, false
}

// intDefinition returns the value of #define rest, the macro id, which
// rest starts with, defined as an integer literal, in parentheses or not.
func intDefinition(rest, id string) (uint64, bool) {
	body := rest[len(id):]
	if strings.HasPrefix(body, "(") { // a function-like macro
		return 0, false
	}
	body = strings.TrimSpace(body)
	if inner, ok := strings.CutPrefix(body, "("); ok {
		if body, ok = strings.CutSuffix(inner, ")"); !ok {
			return 0, false
		}
		body = strings.TrimSpace(body)
	}
	if body == "" || body[0] < '0' || body[0] > '9' {
		return 0, false
	}
	v, err := cInt(body)
	return v, err == nil
}

// cInt parses a C integer literal such as 0x10 or 1UL.
func cInt(tok string) (uint64, error) {
	return strconv.ParseUint(strings.TrimRight(tok, "uUlL"), 0, 64)
}

// bitsPerLong converts a comparison of BITS_PER_LONG with an integer:
// asm-generic/bitsperlong.h makes it 64 with CONFIG_64BIT, 32 without.
// Outside kernel code the atom BITS_PER_LONG == 32 stands for a 64-bit
// configuration compiling the line with a 32-bit long, as its 32-bit vDSO
// does.
func (p *cparser) bitsPerLong(n *cnode) (*kcond.Expr, bool) {
	if len(n.kids) != 2 {
		return nil, false
	}
	a, b := n.kids[0], n.kids[1]
	results, ok := comparisons[p.toks[a.hi]]
	sign := 1
	if a.kind == "num" {
		a, b, sign = b, a, -1
	}
	if !ok || a.kind != "id" || a.name != "BITS_PER_LONG" || b.kind != "num" {
		return nil, false
	}
	v, err := cInt(b.name)
	if err != nil {
		return nil, false
	}
	holds := func(bits uint64) bool { return slices.Contains(results, sign*cmp.Compare(bits, v)) }
	long64, long32 := kcond.Var("CONFIG_64BIT", kcond.Enabled), kcond.Not(kcond.Var("CONFIG_64BIT", kcond.Enabled))
	if !p.code.Kernel {
		atom := kcond.Var(Long32Atom, kcond.Enabled)
		long64, long32 = kcond.And(long64, kcond.Not(atom)), kcond.Or(long32, atom)
	}
	switch at64, at32 := holds(64), holds(32); {
	case at64 == at32:
		return kcond.Const(at64), true
	case at64:
		return long64, true
	}
	return long32, true
}

// flipped maps a comparison operator to the one that holds with its
// operands swapped.
var flipped = map[string]string{"==": "==", "!=": "!=", "<": ">", "<=": ">=", ">": "<", ">=": "<="}

// sizeMacro matches the size constants of linux/sizes.h, such as SZ_64K.
var sizeMacro = regexp.MustCompile(`^SZ_([0-9]+)([KMG])$`)

// pageSize converts a comparison of PAGE_SIZE or PAGE_SHIFT with a size
// into the atom PAGE_SIZE <op> <bytes>, which a build decides from its
// architecture's page sizes (see PageSizeHolds). A size is an integer, an
// SZ_ constant or XEN_PAGE_SIZE, which is 4 KiB.
func (p *cparser) pageSize(n *cnode) (*kcond.Expr, bool) {
	if len(n.kids) != 2 {
		return nil, false
	}
	a, b := n.kids[0], n.kids[1]
	op := p.toks[a.hi]
	if _, ok := comparisons[op]; !ok {
		return nil, false
	}
	page := func(m *cnode) bool { return m.kind == "id" && (m.name == "PAGE_SIZE" || m.name == "PAGE_SHIFT") }
	if !page(a) {
		a, b, op = b, a, flipped[op]
	}
	if !page(a) {
		return nil, false
	}
	var v uint64
	switch {
	case b.kind == "num":
		var err error
		if v, err = cInt(b.name); err != nil {
			return nil, false
		}
	case a.name == "PAGE_SHIFT":
		return nil, false
	case b.kind == "id" && b.name == "XEN_PAGE_SIZE":
		v = 4096
	case b.kind == "id" && sizeMacro.MatchString(b.name):
		m := sizeMacro.FindStringSubmatch(b.name)
		v, _ = strconv.ParseUint(m[1], 10, 64)
		v <<= map[string]uint{"K": 10, "M": 20, "G": 30}[m[2]]
	default:
		return nil, false
	}
	if a.name == "PAGE_SHIFT" {
		if v >= 64 {
			return nil, false
		}
		v = 1 << v
	}
	return kcond.Var(fmt.Sprintf("PAGE_SIZE %s %d", op, v), kcond.Enabled), true
}

// PageSizeHolds tells whether a page size atom, as ParseIf makes them,
// holds with pages of size bytes; ok is false for any other atom.
func PageSizeHolds(atom string, size uint64) (holds, ok bool) {
	f := strings.Fields(atom)
	if len(f) != 3 || f[0] != "PAGE_SIZE" {
		return false, false
	}
	results, ok := comparisons[f[1]]
	v, err := strconv.ParseUint(f[2], 10, 64)
	if !ok || err != nil {
		return false, false
	}
	return slices.Contains(results, cmp.Compare(size, v)), true
}

// macro returns the condition under which macro name is defined, with
// the arch macros mapped to their Kconfig symbols. Outside kernel code an
// x86-64 configuration may also compile the line as 16- or 32-bit code,
// where __i386__ is defined instead of __x86_64__: I386Atom stands for
// that. __ASSEMBLY__ follows code.Assembly.
func macro(name string, code Code) *kcond.Expr {
	if assemblyMacro(name) {
		if code.Assembly == kcond.Unknown {
			return kcond.Var(AssemblyAtom, kcond.Enabled)
		}
		return kcond.Const(code.Assembly == kcond.True)
	}
	s, ok := archMacros[name]
	if !ok {
		return defined(name)
	}
	e := kcond.Var(s, kcond.Enabled)
	if code.Kernel || name != "__i386__" && name != "__x86_64__" {
		return e
	}
	i386 := kcond.Var(I386Atom, kcond.Enabled)
	if name == "__i386__" {
		return kcond.Or(e, kcond.And(kcond.Var("CONFIG_X86_64", kcond.Enabled), i386))
	}
	return kcond.And(e, kcond.Not(i386))
}

// defined returns the condition under which macro name is defined.
func defined(name string) *kcond.Expr {
	if v, ok := knownMacros[name]; ok {
		return kcond.Const(v)
	}
	if !kcond.IsSymbol(name) {
		return kcond.Var("defined("+name+")", kcond.Enabled)
	}
	if base, ok := strings.CutSuffix(name, "_MODULE"); ok && kcond.IsSymbol(base) {
		return kcond.Var(base, kcond.Module)
	}
	return kcond.Var(name, kcond.Builtin)
}

func isIdentByte(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}
