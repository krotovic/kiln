package language

import (
	"fmt"
	"strings"
)

var sprintf = fmt.Sprintf

type local struct {
	slot     int
	typ      *Type
	constant bool
	param    bool
	pos      int // where it is declared
	// For unusedLocals: whether it is read, and set after its declaration, which is let, at at
	used, set bool
	let       *letStmt
	at        span
}

// funcCtx checks the code of one function, method, constructor, field value or module constant.
type funcCtx struct {
	c      *checker
	m      *moduleInfo
	class  *classInfo // the class whose code this is, for this and private members
	fn     *funcInfo  // nil for field values and constants
	scopes []map[string]*local
	// slots are the types of the function's variables, parameters first: every variable gets its own slot
	slots  []*Type
	vars   []localVar // the same variables' names and where they are, by slot
	loops  int
	ctor   bool // in a constructor, where its class's readonly fields may be set
	inInit bool // in a field's value
	// header is set while a for loop's header is checked, where nothing may await
	header bool
	// at is the statement being checked, and declared every variable so far, for unusedLocals
	at       span
	declared []namedLocal
	// lacking is the last field that was found missing, for a tool to add
	lacking *lackingField
}

type namedLocal struct {
	name string
	l    *local
}

func (c *checker) newFuncCtx(m *moduleInfo, class *classInfo, fn *funcInfo) *funcCtx {
	return &funcCtx{c: c, m: m, class: class, fn: fn}
}

func (fc *funcCtx) errorf(pos int, format string, args ...any) {
	fc.c.errorf(fc.m, pos, format, args...)
}

func (fc *funcCtx) push() { fc.scopes = append(fc.scopes, map[string]*local{}) }

// pop leaves a scope, which ends at the byte offset end.
func (fc *funcCtx) pop(end int) {
	last := len(fc.scopes) - 1
	for _, l := range fc.scopes[last] {
		fc.vars[l.slot].to = end
	}
	fc.scopes = fc.scopes[:last]
}

// from moves where a variable starts to be there to after the statement at pos.
func (fc *funcCtx) from(slot, pos int) { fc.vars[slot].from = pos }

func (fc *funcCtx) declare(name string, t *Type, constant bool, pos int) *local {
	return fc.declareAs(name, t, constant, false, pos)
}

// declareParam declares a function's parameter.
func (fc *funcCtx) declareParam(name string, t *Type, pos int) {
	fc.declareAs(name, t, false, true, pos)
}

func (fc *funcCtx) declareAs(name string, t *Type, constant, param bool, pos int) *local {
	scope := fc.scopes[len(fc.scopes)-1]
	if _, dup := scope[name]; dup && name != noName {
		fc.errorf(pos, "%s is already declared here", name)
	}
	l := &local{slot: len(fc.slots), typ: t, constant: constant, param: param, pos: pos}
	fc.slots = append(fc.slots, t)
	fc.vars = append(fc.vars, localVar{from: pos})
	if name == noName {
		return l
	}
	fc.vars[l.slot].name = name
	if param {
		fc.from(l.slot, -1)
	}
	fc.declared = append(fc.declared, namedLocal{name, l})
	scope[name] = l
	fc.record(pos, name, localRef(l, name, fc.m, true))
	return l
}

// record notes a name's occurrence for Analyze.
func (fc *funcCtx) record(pos int, name string, ref Ref) {
	if fc.c.rec != nil {
		fc.c.rec.add(fc.m, pos, name, ref)
	}
}

// probing reports whether name is the completion probe, which Complete puts where the cursor is.
func (fc *funcCtx) probing(name string) bool {
	return fc.c.rec != nil && fc.c.rec.probe != nil && name == probeName
}

func (fc *funcCtx) lookup(name string) *local {
	for i := len(fc.scopes) - 1; i >= 0; i-- {
		if l, ok := fc.scopes[i][name]; ok {
			return l
		}
	}
	return nil
}

// canSee reports whether code here may use a member of owner that may be private.
func (fc *funcCtx) canSee(owner *classInfo, private bool) bool { return !private || fc.class == owner }

// literal is the IR of a literal value.
func literal(v Value) irExpr {
	switch v.kind {
	case Number:
		return &irNum{v: v.num}
	case String:
		return &irStr{s: v.str}
	}
	return &irBool{v: v.b}
}

// expr checks an expression and returns its code and type. want, when not nil, is the type the place it goes
// expects, which gives empty arrays and null their types.
func (fc *funcCtx) expr(n node, want *Type) (irExpr, *Type) {
	switch n := n.(type) {
	case *badNode:
		return bad, typInvalid
	case *literalNode:
		e := literal(n.v)
		return e, e.typeOf()
	case *nullNode:
		t := typNull
		if want != nil && want.isRef() {
			t = want
		}
		return &irNull{irBase{t}}, typNull
	case *thisNode:
		if fc.class == nil {
			fc.errorf(n.pos, "this is only in a class's code")
			return bad, typInvalid
		}
		return &irThis{irBase{fc.class.typ}}, fc.class.typ
	case *nameNode:
		return fc.name(n)
	case *unaryNode:
		x, t := fc.expr(n.x, nil)
		if t.kind == tInvalid {
			return bad, t
		}
		if n.op == "!" {
			if t.kind != tBool {
				fc.errorf(n.pos, "! wants a bool, not a %s", t)
				return bad, typInvalid
			}
			return &irNot{x: x}, typBool
		}
		if t.kind != tNumber {
			fc.errorf(n.pos, "- wants a number, not a %s", t)
			return bad, typInvalid
		}
		return &irNeg{x: x}, typNumber
	case *binaryNode:
		l, lt := fc.expr(n.l, nil)
		r, rt := fc.expr(n.r, nil)
		return fc.binaryOp(n.op, l, r, lt, rt, n.pos)
	case *logicalNode:
		l, lt := fc.expr(n.l, nil)
		r, rt := fc.expr(n.r, nil)
		if (lt.kind != tBool && lt.kind != tInvalid) || (rt.kind != tBool && rt.kind != tInvalid) {
			fc.errorf(n.pos, "%s wants bools, not a %s and a %s", n.op, lt, rt)
			return bad, typInvalid
		}
		return &irLogic{and: n.op == "&&", l: l, r: r}, typBool
	case *condNode:
		cond, ct := fc.expr(n.c, nil)
		if ct.kind != tBool && ct.kind != tInvalid {
			fc.errorf(n.pos, "? wants a bool, not a %s", ct)
		}
		a, at := fc.expr(n.a, want)
		b, bt := fc.expr(n.b, want)
		t := unify(at, bt)
		if t == nil {
			fc.errorf(n.pos, "the sides of ? : are a %s and a %s", at, bt)
			return bad, typInvalid
		}
		return &irCond{irBase{t}, cond, a, b}, t
	case *callNode:
		return fc.call(n)
	case *memberNode:
		return fc.member(n)
	case *indexNode:
		x, xt := fc.expr(n.x, nil)
		i, it := fc.expr(n.i, nil)
		if xt.kind == tInvalid {
			return bad, xt
		}
		if xt.kind == tMap {
			fc.errorf(n.pos, "read a map with get(key), not [ ]")
			return bad, typInvalid
		}
		if xt.kind != tArray {
			fc.errorf(n.pos, "only arrays have elements, not a %s", xt)
			return bad, typInvalid
		}
		if it.kind != tNumber && it.kind != tInvalid {
			fc.errorf(n.i.position(), "an index is a number, not a %s", it)
		}
		return &irIndex{irBase{xt.elem}, x, i, n.pos}, xt.elem
	case *methodCallNode:
		return fc.methodCall(n)
	case *superCallNode:
		fc.errorf(n.pos, "super(…) is only the first statement of a constructor")
		return bad, typInvalid
	case *superMethodNode:
		return fc.superMethod(n)
	case *newNode:
		return fc.newExpr(n)
	case *arrayNode:
		return fc.array(n, want)
	case *mapNode:
		return fc.mapLiteral(n, want)
	case *awaitNode:
		fc.errorf(n.pos, "await can't be part of an expression: put what it gives in a variable first (const x = await …)")
		fc.expr(n.x, nil)
		return bad, typInvalid
	}
	fc.errorf(n.position(), "unexpected expression")
	return bad, typInvalid
}

func unify(a, b *Type) *Type {
	switch {
	case a.kind == tInvalid:
		return b
	case b.kind == tInvalid:
		return a
	case assignable(b, a):
		return a
	case assignable(a, b):
		return b
	}
	return nil
}

func (fc *funcCtx) name(n *nameNode) (irExpr, *Type) {
	if fc.probing(n.name) {
		fc.c.rec.probe.names(fc)
		return bad, typInvalid
	}
	if l := fc.lookup(n.name); l != nil {
		l.used = true
		fc.record(n.pos, n.name, localRef(l, n.name, fc.m, false))
		return &irLocal{irBase{l.typ}, l.slot}, l.typ
	}
	sym := fc.m.symbols[n.name]
	switch {
	case sym != nil && sym.kind == symInvalid:
		return bad, typInvalid
	case sym == nil && stdSigs[n.name] != nil:
		fc.errorf(n.pos, "%s is a function: call it", n.name)
	case sym == nil:
		fc.unknownValue(n.pos, n.name, "unknown name", false)
	case sym.kind == symConst:
		k := sym.konst
		if k.typ == nil {
			fc.errorf(n.pos, "%s is used before it is declared", n.name)
			return bad, typInvalid
		}
		fc.record(n.pos, n.name, fc.c.symbolRef(sym, false, aliasLoc(fc.m, sym, n.name)))
		return &irConst{irBase{k.typ}, k}, k.typ
	case sym.kind == symFunc:
		fc.errorf(n.pos, "%s is a function: call it", n.name)
	case sym.kind == symClass:
		fc.errorf(n.pos, "%s is a class: make one with new %s(…)", n.name, n.name)
	default:
		fc.errorf(n.pos, "%s is a type, not a value", n.name)
	}
	return bad, typInvalid
}

// binaryOp checks a binary operator on operands of types lt and rt, and returns its code and result type; the
// code is bad when it doesn't apply (and says so).
func (fc *funcCtx) binaryOp(op string, l, r irExpr, lt, rt *Type, pos int) (irExpr, *Type) {
	if lt.kind == tInvalid || rt.kind == tInvalid {
		return bad, typInvalid
	}
	switch op {
	case "==", "!=":
		ok := identical(lt, rt) || (lt.kind == tNull && rt.isRef()) || (rt.kind == tNull && lt.isRef()) ||
			(lt.isRef() && rt.isRef() && (assignable(lt, rt) || assignable(rt, lt)))
		if !ok {
			fc.errorf(pos, "%s compares a %s with a %s", op, lt, rt)
			return bad, typInvalid
		}
		return &irEqual{neq: op == "!=", l: l, r: r}, typBool
	case "<", "<=", ">", ">=":
		if !((lt.kind == tNumber && rt.kind == tNumber) || (lt.kind == tString && rt.kind == tString)) {
			fc.errorf(pos, "%s compares numbers or strings, not a %s with a %s", op, lt, rt)
			return bad, typInvalid
		}
		return &irCompare{op: op, l: l, r: r}, typBool
	case "+":
		if (lt.kind == tString || rt.kind == tString) && lt.primitive() && rt.primitive() {
			return &irConcat{l: l, r: r, pos: pos}, typString
		}
	}
	if lt.kind != tNumber || rt.kind != tNumber {
		if op == "+" {
			fc.errorf(pos, "+ wants numbers, or a string and a number, string or bool; not a %s and a %s", lt, rt)
		} else {
			fc.errorf(pos, "%s wants numbers, not a %s and a %s", op, lt, rt)
		}
		return bad, typInvalid
	}
	return &irArith{op: op[0], l: l, r: r, pos: pos}, typNumber
}

// args checks a call's arguments against fn's parameters, each given its parameter's type as the type it wants. An
// optional parameter left out gets its type's zero value.
func (fc *funcCtx) args(pos int, what string, fn *funcInfo, args []node) []irExpr {
	params := fn.params
	unread := fn.decl != nil && fn.decl.unread
	if least := len(params) - fn.omit; !unread && (len(args) < least || len(args) > len(params)) {
		want := plural(len(params))
		if fn.omit > 0 {
			want = fmt.Sprintf("%d to %s", least, plural(len(params)))
		}
		fc.errorf(pos, "%s takes %s, not %d", what, want, len(args))
	}
	out := make([]irExpr, len(args), max(len(args), len(params)))
	for i, a := range args {
		var want *Type
		if i < len(params) {
			want = params[i]
		}
		e, t := fc.expr(a, want)
		if want != nil && !assignable(t, want) {
			fc.errorf(a.position(), "argument %d of %s is a %s, not a %s", i+1, what, t, want)
		}
		out[i] = coerce(e, t, want, a.position())
	}
	for i := len(args); i < len(params); i++ {
		out = append(out, zeroExpr(params[i]))
	}
	return out
}

// coerce puts a number or a bool that goes where a primitive is wanted in its text form.
func coerce(e irExpr, t, want *Type, pos int) irExpr {
	if want == nil || !want.any || (t.kind != tNumber && t.kind != tBool) {
		return e
	}
	return &irStd{irBase{typString}, "str", []irExpr{e}, pos}
}

// zeroExpr is the code of a type's zero value.
func zeroExpr(t *Type) irExpr {
	if t.isRef() {
		return &irNull{irBase{t}}
	}
	if t.primitive() {
		return literal(zeroOf(t))
	}
	return bad
}

// call checks a call of a function by name: one of the module's, an imported one, or the standard library's.
func (fc *funcCtx) call(n *callNode) (irExpr, *Type) {
	pos := n.pos
	if fc.probing(n.name) {
		fc.c.rec.probe.names(fc)
		for _, a := range n.args {
			fc.expr(a, nil)
		}
		return bad, typInvalid
	}
	if l := fc.lookup(n.name); l != nil {
		l.used = true
		fc.errorf(pos, "%s is a variable, not a function", n.name)
		return fc.rest(n.args)
	}
	sym := fc.m.symbols[n.name]
	if sym != nil && sym.kind == symInvalid {
		for _, a := range n.args {
			fc.expr(a, nil)
		}
		return bad, typInvalid
	}
	if sym == nil {
		if sig := stdSigs[n.name]; sig != nil {
			fc.record(pos, n.name, stdRef(n.name, sig))
			return fc.callStd(n, sig)
		}
		fc.unknownValue(pos, n.name, "unknown function", true)
		return fc.rest(n.args)
	}
	if sym.kind != symFunc {
		if sym.kind == symClass {
			i := fc.c.report(fc.m, pos, 0, SeverityError, sprintf("make a %s with new %s(…)", n.name, n.name))
			fc.c.fix(i, Fix{Title: "Write new " + n.name + "(…)", Edits: []Edit{fc.m.edit(pos, pos, "new ")}})
		} else {
			fc.errorf(pos, "%s is not a function", n.name)
		}
		return fc.rest(n.args)
	}
	fn := sym.fn
	if fn.result == nil {
		fc.c.resolveSig(fn, fn.decl, sym.mod)
	}
	fc.record(pos, n.name, fc.c.symbolRef(sym, false, aliasLoc(fc.m, sym, n.name)))
	args := fc.args(pos, n.name, fn, n.args)
	return &irCall{irBase{fn.result}, fn, args, pos}, fn.result
}

func (fc *funcCtx) member(n *memberNode) (irExpr, *Type) {
	pos := n.pos
	x, xt := fc.expr(n.x, nil)
	if fc.probing(n.name) {
		fc.c.rec.probe.members(fc, xt)
		return bad, typInvalid
	}
	if n.name == "" {
		return bad, typInvalid // still to be written
	}
	switch xt.kind {
	case tInvalid:
		return bad, xt
	case tArray, tString, tMap:
		prop := builtinProps[xt.kind]
		if prop.name != n.name {
			if builtinMethods[xt.kind][n.name] != nil {
				fc.errorf(pos, "%s is a method: call it", n.name)
			} else {
				fc.lacks(pos, n.name, xt, false, "a %s has no field %s", xt, n.name)
			}
			return bad, typInvalid
		}
		fc.record(pos, n.name, Ref{Kind: RefBuiltin, Detail: "(property) " + xt.String() + "." + n.name + ": number"})
		return &irLength{x: x}, typNumber
	case tClass:
		ci := xt.class
		f := ci.fieldByName[n.name]
		if f == nil {
			if ci.methods[n.name] != nil {
				fc.errorf(pos, "%s is a method: call it", n.name)
			} else {
				fc.lacks(pos, n.name, xt, false, "%s has no field %s", ci.name, n.name)
			}
			return bad, typInvalid
		}
		if !fc.canSee(f.owner, f.private) {
			fc.errorf(pos, "%s is private to %s", n.name, f.owner.name)
		}
		fc.record(pos, n.name, fieldRef(f.owner.name, f, false))
		return &irField{irBase{f.typ}, x, f, pos}, f.typ
	case tIface:
		f := xt.iface.fields[n.name]
		if f == nil {
			if xt.iface.methods[n.name] != nil {
				fc.errorf(pos, "%s is a method: call it", n.name)
			} else {
				fc.lacks(pos, n.name, xt, false, "%s has no field %s", xt.iface.name, n.name)
			}
			return bad, typInvalid
		}
		fc.record(pos, n.name, fieldRef(xt.iface.name, f, false))
		return &irIfaceField{irBase{f.typ}, x, n.name, pos}, f.typ
	}
	fc.errorf(pos, "a %s has no fields", xt)
	return bad, typInvalid
}

func (fc *funcCtx) methodCall(n *methodCallNode) (irExpr, *Type) {
	pos := n.pos
	x, xt := fc.expr(n.recv, nil)
	if fc.probing(n.name) {
		fc.c.rec.probe.members(fc, xt)
		for _, a := range n.args {
			fc.expr(a, nil)
		}
		return bad, typInvalid
	}
	var fn *funcInfo
	owner := ""
	switch xt.kind {
	case tInvalid:
		for _, a := range n.args {
			fc.expr(a, nil)
		}
		return bad, xt
	case tArray, tString, tMap:
		return fc.builtinMethod(n, x, xt)
	case tClass:
		fn = xt.class.methods[n.name]
		if fn == nil {
			fc.lacks(pos, n.name, xt, true, "%s has no method %s", xt.class.name, n.name)
			return fc.rest(n.args)
		}
		if fns := xt.class.overloads[n.name]; len(fns) > 1 {
			return fc.overloadCall(n, x, xt, fns)
		}
		if !fc.canSee(fn.owner, fn.private) {
			fc.errorf(pos, "%s is private to %s", n.name, fn.owner.name)
		}
		if fn.rest {
			return fc.remoteCall(n, x, xt, fn)
		}
		owner = fn.owner.name
	case tIface:
		fn = xt.iface.methods[n.name]
		if fn == nil {
			fc.lacks(pos, n.name, xt, true, "%s has no method %s", xt.iface.name, n.name)
			return fc.rest(n.args)
		}
		if fn.optional {
			fc.errorf(pos, "%s is optional, so only the host calls it", n.name)
		}
		owner = xt.iface.name
	default:
		fc.errorf(pos, "a %s has no methods", xt)
		return fc.rest(n.args)
	}
	fc.record(pos, n.name, methodRef(owner, fn, false))
	args := fc.args(pos, n.name, fn, n.args)
	return &irMethod{irBase{fn.result}, x, fn, n.name, xt.kind == tIface, args, pos}, fn.result
}

// overloadCall checks a call of a method the class has several of: the one whose parameters the arguments fit,
// the arguments' types taken as they are. A call that fits two is refused.
func (fc *funcCtx) overloadCall(n *methodCallNode, x irExpr, xt *Type, fns []*funcInfo) (irExpr, *Type) {
	pos := n.pos
	exprs := make([]irExpr, len(n.args))
	types := make([]*Type, len(n.args))
	invalid := false
	for i, a := range n.args {
		exprs[i], types[i] = fc.expr(a, nil)
		invalid = invalid || types[i].kind == tInvalid
	}
	var fits []*funcInfo
	for _, f := range fns {
		if !fc.canSee(f.owner, f.private) || len(types) < len(f.params)-f.omit || len(types) > len(f.params) {
			continue
		}
		ok := true
		for i, t := range types {
			if !assignable(t, f.params[i]) {
				ok = false
				break
			}
		}
		if ok {
			fits = append(fits, f)
		}
	}
	if invalid {
		return bad, typInvalid
	}
	names := make([]string, len(types))
	for i, t := range types {
		names[i] = t.String()
	}
	switch {
	case len(fits) == 0:
		fc.errorf(pos, "no method %s of %s takes (%s)", n.name, xt.class.name, strings.Join(names, ", "))
		return bad, typInvalid
	case len(fits) > 1:
		fc.errorf(pos, "the call fits more than one method %s of %s: %s and %s", n.name, xt.class.name,
			fits[0].signature(), fits[1].signature())
		return bad, typInvalid
	}
	fn := fits[0]
	fc.record(pos, n.name, methodRef(fn.owner.name, fn, false))
	args := make([]irExpr, len(exprs), max(len(exprs), len(fn.params)))
	for i, e := range exprs {
		args[i] = coerce(e, types[i], fn.params[i], n.args[i].position())
	}
	for i := len(args); i < len(fn.params); i++ {
		args = append(args, zeroExpr(fn.params[i]))
	}
	return &irMethod{irBase{fn.result}, x, fn, n.name, false, args, pos}, fn.result
}

func (fc *funcCtx) superMethod(n *superMethodNode) (irExpr, *Type) {
	pos := n.pos
	if fc.class == nil || fc.class.super == nil || fc.inInit {
		fc.errorf(pos, "super is only in the methods of a class that extends another")
		return fc.rest(n.args)
	}
	if fc.probing(n.name) {
		fc.c.rec.probe.members(fc, fc.class.super.typ)
		return bad, typInvalid
	}
	if n.name == "" {
		return bad, typInvalid // still to be written
	}
	fn := fc.class.super.methods[n.name]
	if fn == nil || fn.private {
		fc.lacks(pos, n.name, fc.class.super.typ, true, "%s has no method %s", fc.class.super.name, n.name)
		return fc.rest(n.args)
	}
	fc.record(pos, n.name, methodRef(fn.owner.name, fn, false))
	args := fc.args(pos, n.name, fn, n.args)
	return &irSuper{irBase{fn.result}, fn, args, pos}, fn.result
}

// superCall checks super(args) at the start of a constructor.
func (fc *funcCtx) superCall(n *superCallNode) irStmt {
	super := fc.class.super
	args := fc.args(n.pos, "super", super.ctor, n.args)
	return &irSuperCall{ctor: super.ctor, args: args, pos: n.pos}
}

func (fc *funcCtx) newExpr(n *newNode) (irExpr, *Type) {
	m, pos := fc.m, n.pos
	if fc.probing(n.typ.name) {
		fc.c.rec.probe.classes(fc)
		return fc.rest(n.args)
	}
	t := fc.c.resolveType(m, n.typ)
	switch t.kind {
	case tInvalid:
		return fc.rest(n.args)
	case tMap:
		if len(n.args) > 0 {
			fc.errorf(pos, "new Map takes no arguments")
		}
		return &irNewMap{irBase{t}, pos}, t
	case tClass:
		ci := t.class
		if ci == signalBase {
			fc.errorf(pos, "Signal is any signal: make one of a signal declared with signal Name(params)")
			return bad, typInvalid
		}
		if ci.native {
			fc.errorf(pos, "%s is the host's: scripts can't make one", ci.name)
			return bad, typInvalid
		}
		if ci.ctor == nil {
			return bad, typInvalid // it failed to resolve
		}
		args := fc.args(pos, "new "+ci.name, ci.ctor, n.args)
		return &irNew{irBase{t}, ci, args, pos}, t
	}
	fc.errorf(pos, "only classes and maps are made with new, not %s", t)
	return bad, typInvalid
}

func (fc *funcCtx) array(n *arrayNode, want *Type) (irExpr, *Type) {
	pos := n.pos
	var elem *Type
	if want != nil && want.kind == tArray {
		elem = want.elem
	}
	items := make([]irExpr, len(n.items))
	for i, item := range n.items {
		e, t := fc.expr(item, elem)
		items[i] = e
		switch {
		case elem == nil && t.kind != tNull:
			elem = t
		case elem == nil:
		case !assignable(t, elem):
			fc.errorf(item.position(), "an array of %s can't hold a %s", elem, t)
		}
	}
	if elem == nil {
		fc.errorf(pos, "give the array a type, as in let xs: number[] = []")
		return bad, typInvalid
	}
	t := arrayOf(elem)
	return &irArray{irBase{t}, items, pos}, t
}

// mapLiteral checks a map written out. Where a map is wanted, its entries go by that map's types; elsewhere they
// give the map its own.
func (fc *funcCtx) mapLiteral(n *mapNode, want *Type) (irExpr, *Type) {
	var key, elem *Type
	if want != nil && want.kind == tMap {
		key, elem = want.key, want.elem
	}
	out := &irMap{pos: n.pos}
	seen := map[Value]bool{}
	for i, k := range n.keys {
		ke := literal(k.v)
		kt := ke.typeOf()
		if key == nil {
			key = kt
		}
		if !assignable(kt, key) {
			fc.errorf(k.pos, "a map with %s keys can't have the %s key %s", key, kt, k.v.String())
		}
		if seen[k.v] {
			fc.errorf(k.pos, "the key %s is given twice", k.v.String())
		}
		seen[k.v] = true
		v := n.vals[i]
		e, t := fc.expr(v, elem)
		switch {
		case elem == nil && t.kind != tNull:
			elem = t
		case elem == nil:
		case !assignable(t, elem):
			fc.errorf(v.position(), "a map of %s can't hold a %s", elem, t)
		}
		out.keys, out.vals = append(out.keys, ke), append(out.vals, coerce(e, t, elem, v.position()))
	}
	if key == nil || elem == nil {
		fc.errorf(n.pos, "give the map a type, as in let m: Map<string, number> = {}")
		return bad, typInvalid
	}
	out.t = mapOf(key, elem)
	return out, out.t
}
