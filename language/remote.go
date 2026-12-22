package language

import "strconv"

// Calls to other scripts. A host module may declare a native class with a type parameter, whose objects stand for
// scripts that run elsewhere (another instance, another machine):
//
//	export native class Remote<T> {
//	  call(method: string, ...args: T): Promise<T, CallError>
//	}
//
// T is the class or interface of the script it stands for. A method with a rest parameter of type T is a call to
// one of that script's methods: the first argument names it, the others are its arguments and the promise gives its
// result. On a Remote<Shop> they are checked against Shop's method; on a Remote without a type any name and
// arguments go, and the result comes in its text form. The host gets every argument, and gives the result, as
// values of their own types: each signature a script uses is a native of its own in the compiled module.

// checkRest checks the signature of a native method with a rest parameter, whose names of the class's type parameter
// resolveSig leaves alone, and sets fn's types: its method name's, and the result a call without a type gives.
func (c *checker) checkRest(fn *funcInfo, d *funcDecl, m *moduleInfo) {
	param := ""
	if fn.owner != nil {
		param = fn.owner.decl.param
	}
	last := d.params[len(d.params)-1]
	named := func(te *typeExpr) bool { return te != nil && te.name == param && te.dims == 0 && len(te.args) == 0 }
	r := d.result
	ok := param != "" && len(d.params) == 2 && !d.params[0].optional && named(last.typ) &&
		r != nil && r.name == "Promise" && r.dims == 0 && len(r.args) == 2 && named(r.args[0])
	fn.params, fn.names, fn.result = []*Type{typString}, []string{d.params[0].name}, typInvalid
	if ok && c.resolveType(m, d.params[0].typ).kind == tString {
		if e := c.resolveType(m, r.args[1]); e.isErrorClass() {
			fn.rest, fn.result = true, promiseOf(typString, e)
			return
		}
	}
	c.errorf(m, last.pos, "only a method of a native class with a type (class Remote<T>) takes the rest of its arguments, "+
		"as in call(method: string, ...args: T): Promise<T, E>")
}

// resolveRemote is the type of a native class with a type parameter, given the type written for it, if any.
func (c *checker) resolveRemote(m *moduleInfo, ci *classInfo, te *typeExpr) *Type {
	if len(te.args) == 0 {
		return ci.typ
	}
	if len(te.args) > 1 {
		c.errorf(m, te.pos, "%s takes one type: the class or interface of a script", ci.name)
		return typInvalid
	}
	of := c.resolveType(m, te.args[0])
	if of.kind != tInvalid && of.kind != tIface && (of.kind != tClass || of.class.native) {
		c.errorf(m, te.args[0].pos, "%s takes the class or interface of a script, not %s", ci.name, of)
		of = typInvalid
	}
	if of.kind == tInvalid {
		return typInvalid
	}
	return &Type{kind: tClass, class: ci, of: of}
}

// methodOf finds a method of a script's class or interface.
func methodOf(t *Type, name string) *funcInfo {
	if t.kind == tClass {
		return t.class.methods[name]
	}
	return t.iface.methods[name]
}

// crosses reports whether values of type t can go to another script: numbers, strings, bools, the host's objects,
// and arrays and maps of those.
func (t *Type) crosses() bool {
	switch t.kind {
	case tInvalid, tNumber, tString, tBool:
		return true
	case tArray:
		return t.elem.crosses()
	case tMap:
		return t.key.crosses() && t.elem.crosses()
	case tClass:
		return t.class.native
	}
	return false
}

const crossing = "only numbers, strings, bools, the host's objects, and arrays and maps of them go to another script"

// remoteCall checks a call to another script's method through fn, a method with a rest parameter of the type xt.
func (fc *funcCtx) remoteCall(n *methodCallNode, x irExpr, xt *Type, fn *funcInfo) (irExpr, *Type) {
	pos, failure := n.pos, fn.result.key
	if len(n.args) == 0 {
		fc.errorf(pos, "%s takes the name of a method, then its arguments", n.name)
		return bad, typInvalid
	}
	call := &funcInfo{name: fn.name, mod: fn.mod, pos: fn.pos, decl: fn.decl, native: fn.native, owner: fn.owner, rest: true,
		params: []*Type{typString}, names: fn.names, result: fn.result}
	name, nt := fc.expr(n.args[0], typString)
	if nt.kind != tString && nt.kind != tInvalid {
		fc.errorf(n.args[0].position(), "%s takes the name of a method, not a %s", n.name, nt)
	}
	args := []irExpr{name}
	if xt.of == nil {
		for i, a := range n.args[1:] {
			e, t := fc.expr(a, nil)
			if !t.crosses() {
				fc.errorf(a.position(), "argument %d of %s is a %s: %s", i+2, n.name, t, crossing)
				t = typInvalid
			}
			args = append(args, e)
			call.params, call.names = append(call.params, t), append(call.names, "arg"+strconv.Itoa(i+1))
		}
	} else {
		lit, ok := n.args[0].(*literalNode)
		if !ok || lit.v.kind != String {
			fc.errorf(n.args[0].position(), "name the method of %s in quotes", xt.of)
			return bad, typInvalid
		}
		m := methodOf(xt.of, lit.v.str)
		if m == nil || m.private {
			fc.errorf(lit.position(), "%s has no public method %s", xt.of, lit.v.str)
			return bad, typInvalid
		}
		if m.result == nil {
			fc.c.resolveSig(m, m.decl, m.mod)
		}
		result := m.result
		if result.kind == tPromise {
			// The one that answers doesn't wait for its own promises.
			if result.elem.kind != tVoid {
				fc.errorf(lit.position(), "%s is async: only a method that returns its value at once answers a call", m.name)
			}
			result = typVoid
		}
		if result.kind != tVoid && !result.crosses() {
			fc.errorf(lit.position(), "%s returns a %s: %s", m.name, result, crossing)
			result = typInvalid
		}
		for i, p := range m.params {
			if !p.crosses() {
				fc.errorf(lit.position(), "%s of %s is a %s: %s", m.names[i], m.name, p, crossing)
			}
		}
		fc.record(lit.position()+1, m.name, methodRef(xt.of.String(), m, false))
		args = append(args, fc.args(pos, m.name, m, n.args[1:])...)
		call.params, call.names = append(call.params, m.params...), append(append([]string{}, call.names...), m.names...)
		call.omit, call.result = m.omit, promiseOf(result, failure)
	}
	call = fc.c.remote(call)
	fc.record(pos, n.name, methodRef(xt.String(), call, false))
	return &irMethod{irBase{call.result}, x, call, n.name, false, args, pos}, call.result
}

// remote is the one funcInfo for calls with call's signature, so the module gets one native for them.
func (c *checker) remote(call *funcInfo) *funcInfo {
	key := call.mod.id + ":" + call.owner.name + "." + call.name + canonSig(call)
	if have := c.remotes[key]; have != nil {
		return have
	}
	if c.remotes == nil {
		c.remotes = map[string]*funcInfo{}
	}
	c.remotes[key] = call
	return call
}
