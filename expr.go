// Package kcond represents and evaluates the conditions under which kernel
// code is built: Kbuild presence conditions and C preprocessor regions over
// Kconfig symbols.
package kcond

import (
	"encoding/binary"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
)

// Op is the kind of an Expr node.
type Op uint8

const (
	OpConst Op = iota
	OpVar
	OpNot
	OpAnd
	OpOr
)

// State is the tristate value a variable tests for.
type State uint8

const (
	Enabled State = iota // =y or =m
	Builtin              // =y
	Module               // =m
)

// Expr is an immutable boolean condition. Variables named CONFIG_* are
// Kconfig symbols; any other variable is an opaque atom (a make function, a
// non-Kconfig macro, a comparison) whose value is unknown. The constructors
// keep expressions normalized and share their nodes, so equal expressions
// are the same pointer, with equal String forms.
type Expr struct {
	Op    Op
	Val   bool    // OpConst
	Name  string  // OpVar
	State State   // OpVar on CONFIG_ symbols
	Args  []*Expr // OpNot, OpAnd, OpOr

	id   uint64                 // unique among the nodes, for hashes and sets
	leaf string                 // the String form of a constant or a variable
	size int                    // the length of the String form
	text atomic.Pointer[string] // the String form of a Not, AND or OR, once written
}

var (
	trueExpr  = &Expr{Op: OpConst, Val: true, id: newID(), leaf: "true", size: len("true")}
	falseExpr = &Expr{Op: OpConst, Val: false, id: newID(), leaf: "false", size: len("false")}
)

// Const returns the constant v.
func Const(v bool) *Expr {
	if v {
		return trueExpr
	}
	return falseExpr
}

// IsConst reports whether e is the constant v.
func (e *Expr) IsConst(v bool) bool { return e.Op == OpConst && e.Val == v }

// Var returns a variable. st is ignored for opaque atoms.
func Var(name string, st State) *Expr {
	if !IsSymbol(name) {
		st = Enabled
	}
	return intern(OpVar, name, st, nil)
}

// IsSymbol reports whether name is a Kconfig symbol rather than an opaque
// atom.
func IsSymbol(name string) bool {
	return len(name) > len("CONFIG_") && strings.HasPrefix(name, "CONFIG_") && isIdent(name)
}

// Not returns the negation of e.
func Not(e *Expr) *Expr {
	switch e.Op {
	case OpConst:
		return Const(!e.Val)
	case OpNot:
		return e.Args[0]
	}
	return intern(OpNot, "", Enabled, []*Expr{e})
}

// And returns the conjunction of es.
func And(es ...*Expr) *Expr { return nary(OpAnd, es) }

// Or returns the disjunction of es.
func Or(es ...*Expr) *Expr { return nary(OpOr, es) }

// nary flattens, folds constants, removes duplicates and complements, and
// applies absorption (A || A && B == A).
func nary(op Op, es []*Expr) *Expr {
	identity, absorbing := op == OpAnd, op != OpAnd
	// An operand alone besides the identity is normalized already, as
	// only nary builds an AND or an OR.
	var only *Expr
	operands := 0
	for _, e := range es {
		if !e.IsConst(identity) {
			only, operands = e, operands+1
		}
	}
	if operands == 1 {
		return only
	}
	var args []*Expr
	seen := map[*Expr]bool{}
	var add func(e *Expr) bool
	add = func(e *Expr) bool {
		switch {
		case e.IsConst(identity):
			return true
		case e.Op == OpConst:
			return false
		case e.Op == op:
			for _, a := range e.Args {
				if !add(a) {
					return false
				}
			}
			return true
		}
		if !seen[e] {
			seen[e] = true
			args = append(args, e)
		}
		return true
	}
	for _, e := range es {
		if !add(e) {
			return Const(absorbing)
		}
	}
	for _, a := range args {
		// A and !A: Not folds only constants and double negations, so
		// the pair has a Not of another argument.
		if a.Op == OpNot && seen[a.Args[0]] {
			return Const(absorbing)
		}
		// A || B || !(A || B): the complement of an OR that was flattened
		// into the arguments; dually for AND.
		if a.Op == OpNot && a.Args[0].Op == op && !slices.ContainsFunc(a.Args[0].Args, func(e *Expr) bool { return !seen[e] }) {
			return Const(absorbing)
		}
	}
	args, short := tristate(op, args)
	if short {
		return Const(absorbing)
	}
	if settled, ok := settle(op, args); ok {
		return nary(op, settled)
	}
	args = absorb(op, args)
	if op == OpOr {
		if e := hoist(args); e != nil {
			return e
		}
	}
	switch len(args) {
	case 0:
		return Const(identity)
	case 1:
		return args[0]
	}
	// Order by symbol name first, so !A sorts next to A.
	slices.SortFunc(args, func(a, b *Expr) int {
		if c := compareText(a, b, true); c != 0 {
			return c
		}
		return compareText(a, b, false)
	})
	return intern(op, "", Enabled, args)
}

// tristate merges the states one symbol is tested for: in an Or, X=y and
// X=m make X, and X covers both; in an And, X=y with X=m (or with !X) is
// false, X=y or X=m makes X redundant, and !X=y with !X=m makes !X. short
// reports that the result is the absorbing constant.
func tristate(op Op, args []*Expr) (out []*Expr, short bool) {
	// The tests of each symbol: a bit for each state, and the same bits
	// shifted by negated for its negations. Only a symbol tested twice
	// merges.
	const negated = 3
	tests := map[string]uint8{}
	twice := false
	for _, a := range args {
		if l, ok := litOf(a); ok {
			bit := uint8(1) << l.st
			if l.neg {
				bit <<= negated
			}
			twice = twice || tests[l.name] != 0
			tests[l.name] |= bit
		}
	}
	if !twice {
		return args, false
	}
	drop := map[lit]bool{}
	var add []*Expr
	for name, bits := range tests {
		st := func(s State) bool { return bits&(1<<s) != 0 }
		neg := func(s State) bool { return bits&(1<<(s+negated)) != 0 }
		if bits&(1<<negated-1) != 0 {
			switch {
			case op == OpOr && st(Enabled):
				drop[lit{name, Builtin, false}], drop[lit{name, Module, false}] = true, true
			case op == OpOr && st(Builtin) && st(Module):
				drop[lit{name, Builtin, false}], drop[lit{name, Module, false}] = true, true
				add = append(add, Var(name, Enabled))
			case op == OpAnd && st(Builtin) && st(Module):
				return nil, true
			case op == OpAnd && (st(Builtin) || st(Module)) && neg(Enabled):
				return nil, true
			case op == OpAnd && st(Enabled) && (st(Builtin) || st(Module)):
				drop[lit{name, Enabled, false}] = true
			}
			// X=y excludes X=m and the other way round; X without one
			// state is the other.
			for _, pair := range [][2]State{{Builtin, Module}, {Module, Builtin}} {
				have, not := pair[0], pair[1]
				switch {
				case op != OpAnd:
				case st(have) && neg(not):
					drop[lit{name, not, true}] = true
				case st(Enabled) && !st(Builtin) && !st(Module) && neg(not) && !neg(have):
					drop[lit{name, Enabled, false}], drop[lit{name, not, true}] = true, true
					add = append(add, Var(name, have))
				}
			}
		}
		if op == OpAnd && neg(Builtin) && neg(Module) {
			drop[lit{name, Builtin, true}], drop[lit{name, Module, true}] = true, true
			add = append(add, Not(Var(name, Enabled)))
		}
	}
	if len(drop) == 0 && len(add) == 0 {
		return args, false
	}
	for _, a := range args {
		if l, ok := litOf(a); !ok || !drop[l] {
			out = append(out, a)
		}
	}
	return append(out, add...), false
}

// lit is a test of a symbol for a state, negated or not.
type lit struct {
	name string
	st   State
	neg  bool
}

// litOf returns the test e is, when it is one.
func litOf(e *Expr) (lit, bool) {
	v, neg := e, false
	if e.Op == OpNot {
		v, neg = e.Args[0], true
	}
	if v.Op != OpVar || !IsSymbol(v.Name) {
		return lit{}, false
	}
	return lit{v.Name, v.State, neg}, true
}

// hoist factors the terms every argument of an Or shares:
// (A && T) || (B && T) becomes (A || B) && T. It returns nil when there
// is nothing to factor.
func hoist(args []*Expr) *Expr {
	if len(args) < 2 {
		return nil
	}
	if !slices.ContainsFunc(args, func(a *Expr) bool { return a.Op == OpAnd }) {
		return nil // distinct arguments alone share no term
	}
	terms := func(e *Expr) []*Expr {
		if e.Op == OpAnd {
			return e.Args
		}
		return []*Expr{e}
	}
	common := map[*Expr]bool{}
	for _, t := range terms(args[0]) {
		common[t] = true
	}
	for _, a := range args[1:] {
		keep := map[*Expr]bool{}
		for _, t := range terms(a) {
			if common[t] {
				keep[t] = true
			}
		}
		common = keep
	}
	if len(common) == 0 {
		return nil
	}
	var rest, shared []*Expr
	for _, a := range args {
		var r []*Expr
		for _, t := range terms(a) {
			if !common[t] {
				r = append(r, t)
			}
		}
		rest = append(rest, And(r...))
	}
	for t := range common {
		shared = append(shared, t)
	}
	return And(append(shared, Or(rest...))...)
}

// settle simplifies the arguments by one another: a term of an AND nested
// in an OR of the AND is dropped when the AND asserts it, so that
// A && (A && B || C) is A && (B || C); dually, A || (A || B) && C is
// A || B && C. ok reports a change, after which the arguments are read again.
func settle(op Op, args []*Expr) (out []*Expr, ok bool) {
	dual := OpOr
	if op == OpOr {
		dual = OpAnd
	}
	if !slices.ContainsFunc(args, func(a *Expr) bool { return a.Op == dual }) {
		return args, false
	}
	keys := map[*Expr]bool{}
	for _, a := range args {
		keys[a] = true
	}
	out = make([]*Expr, 0, len(args))
	for _, a := range args {
		if a.Op != dual {
			out = append(out, a)
			continue
		}
		changed := false
		members := make([]*Expr, 0, len(a.Args))
		for _, m := range a.Args {
			if m.Op == op && slices.ContainsFunc(m.Args, func(t *Expr) bool { return keys[t] }) {
				m, changed = nary(op, slices.DeleteFunc(slices.Clone(m.Args), func(t *Expr) bool { return keys[t] })), true
			}
			members = append(members, m)
		}
		if changed {
			a, ok = nary(dual, members), true
		}
		out = append(out, a)
	}
	return out, ok
}

// absorb drops every argument whose dual-operator terms are a superset of
// another argument's: in an Or, A && B is dropped next to A. The arguments
// are indexed by their sorted terms, and the proper subsets of an
// argument's terms are looked up, so that an OR of thousands of options
// costs its arguments, not their pairs; an argument of more than maxAbsorb
// terms, or of more subsets than there are arguments, is compared with
// every other.
func absorb(op Op, args []*Expr) []*Expr {
	dual := OpOr
	if op == OpOr {
		dual = OpAnd
	}
	if !slices.ContainsFunc(args, func(a *Expr) bool { return a.Op == dual }) {
		return args // an argument of one term has no proper subset
	}
	terms := make([][]uint64, len(args))
	index := map[string]bool{}
	for i, a := range args {
		ks := []uint64{a.id}
		if a.Op == dual {
			ks = make([]uint64, len(a.Args))
			for j, t := range a.Args {
				ks[j] = t.id
			}
			slices.Sort(ks)
		}
		terms[i] = ks
		index[idsKey(ks)] = true
	}
	var out []*Expr
	for i, a := range args {
		if !absorbed(index, terms, i) {
			out = append(out, a)
		}
	}
	return out
}

// maxAbsorb bounds the terms whose subsets absorb looks up.
const maxAbsorb = 12

// absorbed tells whether argument i's terms have a proper, non-empty subset
// that is an argument of its own.
func absorbed(index map[string]bool, terms [][]uint64, i int) bool {
	ks := terms[i]
	n := len(ks)
	if n > maxAbsorb || 1<<n > len(terms) {
		set := map[uint64]bool{}
		for _, k := range ks {
			set[k] = true
		}
		for j, other := range terms {
			if j != i && len(other) < n && !slices.ContainsFunc(other, func(k uint64) bool { return !set[k] }) {
				return true
			}
		}
		return false
	}
	var sub []uint64
	for mask := 1; mask < 1<<n-1; mask++ {
		sub = sub[:0]
		for b := range n {
			if mask&(1<<b) != 0 {
				sub = append(sub, ks[b])
			}
		}
		if index[idsKey(sub)] {
			return true
		}
	}
	return false
}

// idsKey is a map key for a list of node ids.
func idsKey(ids []uint64) string {
	b := make([]byte, 0, 8*len(ids))
	for _, id := range ids {
		b = binary.LittleEndian.AppendUint64(b, id)
	}
	return string(b)
}

// String renders e in the syntax Parse accepts. Opaque atoms that are not
// identifiers, or are named true or false, are quoted.
func (e *Expr) String() string {
	if e.Op == OpConst || e.Op == OpVar {
		return e.leaf
	}
	if s := e.text.Load(); s != nil {
		return *s
	}
	var b strings.Builder
	b.Grow(e.size)
	e.write(&b, false, 0)
	s := b.String()
	e.text.Store(&s)
	return s
}

// Len is the length of e's String form, which it does not write.
func (e *Expr) Len() int { return e.size }

// Brief is the String form of e with each OR of more than limit
// alternatives cut to the first limit-1 of them and the number of the
// others: A || B || C || D || E || ... (9 more). Parse does not read it.
func (e *Expr) Brief(limit int) string {
	var b strings.Builder
	e.write(&b, false, limit)
	return b.String()
}

// write writes the String form of e, an AND or OR in parentheses as an
// operand, and with a positive limit a long OR cut short (see Brief).
func (e *Expr) write(b *strings.Builder, operand bool, limit int) {
	switch e.Op {
	case OpConst, OpVar:
		b.WriteString(e.leaf)
		return
	case OpNot:
		b.WriteByte('!')
		e.Args[0].write(b, true, limit)
		return
	}
	sep, args := " && ", e.Args
	if e.Op == OpOr {
		sep = " || "
		if limit > 0 && len(args) > limit {
			args = args[:limit-1]
		}
	}
	if operand {
		b.WriteByte('(')
	}
	for i, a := range args {
		if i > 0 {
			b.WriteString(sep)
		}
		a.write(b, true, limit)
	}
	if more := len(e.Args) - len(args); more > 0 {
		fmt.Fprintf(b, " || ... (%d more)", more)
	}
	if operand {
		b.WriteByte(')')
	}
}

// measure returns the String form of a variable, and the length of the
// String form of a node whose arguments are measured.
func (e *Expr) measure() (leaf string, size int) {
	switch e.Op {
	case OpVar:
		switch {
		case e.State == Builtin:
			leaf = e.Name + "=y"
		case e.State == Module:
			leaf = e.Name + "=m"
		case !isIdent(e.Name) || e.Name == "true" || e.Name == "false":
			leaf = strconv.Quote(e.Name)
		default:
			leaf = e.Name
		}
		return leaf, len(leaf)
	case OpNot:
		return "", len("!") + e.Args[0].operandSize()
	}
	size = len(" && ") * (len(e.Args) - 1)
	for _, a := range e.Args {
		size += a.operandSize()
	}
	return "", size
}

// operandSize is the length of e's String form as an operand.
func (e *Expr) operandSize() int {
	if e.Op == OpAnd || e.Op == OpOr {
		return e.size + len("()")
	}
	return e.size
}

// Config maps the symbols set in a .config to 'y' or 'm'. Symbols that are
// not set are absent.
type Config map[string]byte

// Tri is a three-valued truth value.
type Tri uint8

const (
	False Tri = iota
	True
	Unknown
)

func (t Tri) String() string { return [...]string{"false", "true", "unknown"}[t] }

// Eval evaluates e against cfg in Kleene logic: opaque atoms are Unknown.
func (e *Expr) Eval(cfg Config) Tri {
	switch e.Op {
	case OpConst:
		if e.Val {
			return True
		}
		return False
	case OpVar:
		if !IsSymbol(e.Name) {
			return Unknown
		}
		return triOf(match(e.State, cfg[e.Name]))
	case OpNot:
		switch e.Args[0].Eval(cfg) {
		case True:
			return False
		case False:
			return True
		}
		return Unknown
	}
	short, res := False, True // And: False short-circuits
	if e.Op == OpOr {
		short, res = True, False
	}
	for _, a := range e.Args {
		switch a.Eval(cfg) {
		case short:
			return short
		case Unknown:
			res = Unknown
		}
	}
	return res
}

func triOf(b bool) Tri {
	if b {
		return True
	}
	return False
}

func match(st State, v byte) bool {
	switch st {
	case Builtin:
		return v == 'y'
	case Module:
		return v == 'm'
	}
	return v == 'y' || v == 'm'
}

// Symbols returns the sorted Kconfig symbols e refers to.
func (e *Expr) Symbols() []string { return e.vars(true) }

// Opaque returns the sorted opaque atoms e refers to.
func (e *Expr) Opaque() []string { return e.vars(false) }

func (e *Expr) vars(symbols bool) []string {
	set := map[string]bool{}
	e.walkVars(func(v *Expr) {
		if IsSymbol(v.Name) == symbols {
			set[v.Name] = true
		}
	})
	out := make([]string, 0, len(set))
	for v := range set {
		out = append(out, v)
	}
	slices.Sort(out)
	return out
}

// maxRelaxAtoms bounds the atoms Relax enumerates.
const maxRelaxAtoms = 12

// Relax removes the opaque atoms of e by existential quantification: the
// result holds for a setting of the Kconfig symbols when e holds for some
// value of the atoms. Past maxRelaxAtoms atoms it gives up and returns true.
func Relax(e *Expr) *Expr {
	atoms := e.Opaque()
	if len(atoms) == 0 {
		return e
	}
	if len(atoms) > maxRelaxAtoms {
		return Const(true)
	}
	terms := make([]*Expr, 0, 1<<len(atoms))
	for mask := range 1 << len(atoms) {
		vals := map[string]bool{}
		for i, a := range atoms {
			vals[a] = mask&(1<<i) != 0
		}
		terms = append(terms, Subst(e, func(a string) *Expr {
			if v, ok := vals[a]; ok {
				return Const(v)
			}
			return nil
		}))
	}
	return Or(terms...)
}

// Subst replaces each opaque atom of e by f's expression for it; one f
// returns nil for stays.
func Subst(e *Expr, f func(atom string) *Expr) *Expr {
	return Rewrite(e, func(v *Expr) *Expr {
		if IsSymbol(v.Name) {
			return nil
		}
		return f(v.Name)
	})
}

// With returns e with atom replaced by the constant v.
func With(e *Expr, atom string, v bool) *Expr {
	return Subst(e, func(a string) *Expr {
		if a == atom {
			return Const(v)
		}
		return nil
	})
}

// Rewrite replaces each variable of e, a symbol test or an opaque atom, by
// f's expression for it; one f returns nil for stays.
func Rewrite(e *Expr, f func(v *Expr) *Expr) *Expr {
	switch e.Op {
	case OpConst:
		return e
	case OpVar:
		if r := f(e); r != nil {
			return r
		}
		return e
	case OpNot:
		return Not(Rewrite(e.Args[0], f))
	}
	args := make([]*Expr, len(e.Args))
	for i, a := range e.Args {
		args[i] = Rewrite(a, f)
	}
	if e.Op == OpAnd {
		return And(args...)
	}
	return Or(args...)
}

// maxTableSymbols bounds the truth tables Implies enumerates.
const maxTableSymbols = 20

// Implies reports whether a implies b for every assignment, treating opaque
// atoms as free booleans. ok is false when the variables are too many to
// enumerate.
func Implies(a, b *Expr) (implies, ok bool) {
	vars := slices.Compact(slices.Sorted(slices.Values(append(
		append(a.Symbols(), b.Symbols()...), append(a.Opaque(), b.Opaque()...)...))))
	if len(vars) > maxTableSymbols {
		return false, false
	}
	// Opaque atoms and symbols tested only as enabled range over two
	// values; symbols tested for =y or =m range over n, y and m.
	vals := make([][]byte, len(vars))
	tri := map[string]bool{}
	for _, e := range []*Expr{a, b} {
		e.walkVars(func(v *Expr) {
			if v.State != Enabled {
				tri[v.Name] = true
			}
		})
	}
	n := 1
	for i, v := range vars {
		vals[i] = []byte{0, 'y'}
		if tri[v] {
			vals[i] = []byte{0, 'y', 'm'}
		}
		n *= len(vals[i])
		if n > 1<<maxTableSymbols {
			return false, false
		}
	}
	cfg := Config{}
	for row := range n {
		for i, v := range vars {
			cfg[v] = vals[i][row%len(vals[i])]
			row /= len(vals[i])
		}
		if a.eval2(cfg) && !b.eval2(cfg) {
			return false, true
		}
	}
	return true, true
}

// Equal reports whether a and b are equivalent; see Implies.
func Equal(a, b *Expr) (equal, ok bool) {
	ab, ok := Implies(a, b)
	if !ok || !ab {
		return false, ok
	}
	return Implies(b, a)
}

func (e *Expr) walkVars(f func(*Expr)) {
	if e.Op == OpVar {
		f(e)
	}
	for _, a := range e.Args {
		a.walkVars(f)
	}
}

// eval2 evaluates e with opaque atoms assigned in cfg like symbols.
func (e *Expr) eval2(cfg Config) bool {
	switch e.Op {
	case OpConst:
		return e.Val
	case OpVar:
		return match(e.State, cfg[e.Name])
	case OpNot:
		return !e.Args[0].eval2(cfg)
	case OpAnd:
		for _, a := range e.Args {
			if !a.eval2(cfg) {
				return false
			}
		}
		return true
	}
	for _, a := range e.Args {
		if a.eval2(cfg) {
			return true
		}
	}
	return false
}

// Parse parses the syntax String renders: identifiers, optionally suffixed
// with =y or =m, quoted opaque atoms, !, &&, ||, parentheses, true and
// false.
func Parse(s string) (*Expr, error) {
	p := &parser{s: s}
	e, err := p.or()
	if err != nil {
		return nil, err
	}
	if p.skipSpace(); p.pos < len(p.s) {
		return nil, p.errorf("unexpected %q", p.s[p.pos:])
	}
	return e, nil
}

type parser struct {
	s   string
	pos int
}

func (p *parser) errorf(format string, args ...any) error {
	return fmt.Errorf("kcond: parse %q at %d: %s", p.s, p.pos, fmt.Sprintf(format, args...))
}

func (p *parser) skipSpace() {
	for p.pos < len(p.s) && (p.s[p.pos] == ' ' || p.s[p.pos] == '\t') {
		p.pos++
	}
}

func (p *parser) accept(tok string) bool {
	p.skipSpace()
	if strings.HasPrefix(p.s[p.pos:], tok) {
		p.pos += len(tok)
		return true
	}
	return false
}

func (p *parser) or() (*Expr, error) {
	return p.list(OpOr, "||", p.and)
}

func (p *parser) and() (*Expr, error) {
	return p.list(OpAnd, "&&", p.unary)
}

func (p *parser) list(op Op, tok string, next func() (*Expr, error)) (*Expr, error) {
	e, err := next()
	if err != nil {
		return nil, err
	}
	args := []*Expr{e}
	for p.accept(tok) {
		e, err := next()
		if err != nil {
			return nil, err
		}
		args = append(args, e)
	}
	return nary(op, args), nil
}

func (p *parser) unary() (*Expr, error) {
	switch {
	case p.accept("!"):
		e, err := p.unary()
		if err != nil {
			return nil, err
		}
		return Not(e), nil
	case p.accept("("):
		e, err := p.or()
		if err != nil {
			return nil, err
		}
		if !p.accept(")") {
			return nil, p.errorf("missing )")
		}
		return e, nil
	}
	if p.pos < len(p.s) && p.s[p.pos] == '"' {
		q, err := strconv.QuotedPrefix(p.s[p.pos:])
		if err != nil {
			return nil, p.errorf("bad quoted atom")
		}
		p.pos += len(q)
		name, _ := strconv.Unquote(q)
		return Var(name, Enabled), nil
	}
	start := p.pos
	for p.pos < len(p.s) && isIdentByte(p.s[p.pos]) {
		p.pos++
	}
	name := p.s[start:p.pos]
	switch name {
	case "":
		return nil, p.errorf("expected an operand")
	case "true", "false":
		return Const(name == "true"), nil
	}
	st := Enabled
	if strings.HasPrefix(p.s[p.pos:], "=") {
		switch {
		case strings.HasPrefix(p.s[p.pos:], "=y"):
			st = Builtin
		case strings.HasPrefix(p.s[p.pos:], "=m"):
			st = Module
		default:
			return nil, p.errorf("expected =y or =m")
		}
		p.pos += 2
	}
	return Var(name, st), nil
}

func isIdent(s string) bool {
	for i := range len(s) {
		if !isIdentByte(s[i]) {
			return false
		}
	}
	return s != ""
}

func isIdentByte(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}
