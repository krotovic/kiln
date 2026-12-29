package language

import (
	"sort"
	"strings"
)

// keywords can't be names in scripts. void is a type; constructor, of, from, as, readonly, private, native,
// default, async and error are words only where the grammar expects them.
var keywords = map[string]bool{
	"let": true, "const": true, "function": true, "class": true, "interface": true, "type": true,
	"extends": true, "implements": true, "new": true, "this": true, "super": true, "return": true, "if": true,
	"else": true, "while": true, "for": true, "break": true, "continue": true, "import": true, "export": true,
	"null": true, "true": true, "false": true, "void": true, "undefined": true, "await": true,
}

// The grammar of a module, on top of the expression grammar (parser.go):
//
//	module  = { import } { [ "export" [ "default" ] ] decl }
//	import  = "import" ( name [ "," names ] | names ) "from" string [ ";" ]   (a lone name is the default export)
//	names   = "{" name [ "as" name ] { "," name [ "as" name ] } "}"
//	decl    = class | interface | signal | "type" name "=" type | function | "const" name [ ":" type ] "=" cond
//	class   = [ "native" ] [ "error" ] "class" name [ "<" name ">" ] [ "extends" name ]
//	          [ "implements" type { "," type } ]
//	          "{" { member } "}"
//	interface = "interface" name [ "<" name [ "extends" type ] { "," name [ "extends" type ] } ">" ]
//	          [ "extends" type { "," type } ] "{" { member } "}"
//	signal  = { name } "signal" name "(" [ name ":" type { "," name ":" type } ] ")"
//	          (the names before signal are its tags, the host's to read; signal is a word only there)
//	member  = { "private" | "readonly" } ( name [ "?" ] ":" type [ "=" cond ] | [ "async" ] name params [ ":" type ]
//	          block | "constructor" params block )
//	function = [ "native" ] [ "async" ] "function" name params [ ":" type ] ( block | ";" )
//	params  = "(" [ name [ "?" ] ":" type { "," name [ "?" ] ":" type } ] [ "," "..." name ":" type ] ")"
//	stmt    = block | "let" | "const" ... | "if" | "while" | "for" | "break" | "continue" | "return" [ cond ]
//	          | target ( "=" | "+=" | "-=" | "*=" | "/=" | "%=" ) cond | target ( "++" | "--" ) | cond
//	let     = ( "let" | "const" ) ( name [ ":" type ] [ "=" cond ] | "[" name "," name "]" "=" cond )
//
// await x is a unary operator; the checker takes it only as the whole value of a statement.
//
// Statements end with ; or at a line break, a } or the end, so semicolons are optional as in TypeScript; a return
// followed by a line break returns nothing.

// parseModule reads a script module. native allows native classes and functions (host modules only).
func parseModule(src string, limits ScriptLimits, native bool) (*moduleAST, error) {
	if len(src) > limits.MaxSource {
		return nil, compileErr(0, "longer than %d bytes", limits.MaxSource)
	}
	toks, comments, err := lexScript(src)
	if err != nil {
		return nil, err
	}
	p := &parser{toks: toks, script: true, native: native, src: src, comments: comments,
		limits: Limits{MaxDepth: limits.MaxNesting, MaxNodes: int(^uint(0) >> 1), MaxString: limits.MaxString}}
	m := &moduleAST{}
	for p.isWord("import") {
		imp, err := p.importDecl()
		if err != nil {
			return nil, err
		}
		imp.end = p.lastEnd()
		m.imports = append(m.imports, imp)
	}
	for p.peek().kind != tokEOF {
		d, err := p.decl()
		if err != nil {
			return nil, err
		}
		m.decls = append(m.decls, d)
	}
	return m, nil
}

// ModuleImports lists what a script module imports, in order, without checking it, so a host can find a
// module's dependencies (and the modules that depend on one) from its source alone.
func ModuleImports(src string) ([]string, error) {
	m, err := parseModule(src, DefaultScriptLimits, false)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(m.imports))
	for _, imp := range m.imports {
		out = append(out, imp.from)
	}
	return out, nil
}

func (p *parser) isWord(w string) bool {
	t := p.peek()
	return t.kind == tokIdent && t.text == w
}

// word consumes the keyword w or fails.
func (p *parser) word(w string) (token, error) {
	t := p.peek()
	if t.kind != tokIdent || t.text != w {
		return t, compileErr(t.pos, "expected %s but found %s", w, describe(t))
	}
	return p.next(), nil
}

// op consumes the operator o or fails.
func (p *parser) op(o string) (token, error) {
	t := p.peek()
	if t.kind != tokOp || t.text != o {
		return t, compileErr(t.pos, "expected %s but found %s", o, describe(t))
	}
	return p.next(), nil
}

// name consumes a name that isn't a keyword.
func (p *parser) name(what string) (token, error) {
	t := p.peek()
	if t.kind != tokIdent || keywords[t.text] {
		return t, compileErr(t.pos, "expected %s but found %s", what, describe(t))
	}
	return p.next(), nil
}

// declName consumes a declaration's name, whose place is held by noName where it is missing and the parser goes on.
func (p *parser) declName(what string) (token, error) {
	if t := p.peek(); p.tolerant && (t.nl || t.kind != tokIdent || keywords[t.text]) {
		return token{kind: tokIdent, text: noName, pos: t.pos}, p.fail(t.pos, "expected %s but found %s", what, describe(t))
	}
	return p.name(what)
}

// end finishes a statement: a ;, or nothing before a line break, a } or the end.
func (p *parser) end() error {
	t := p.peek()
	if t.kind == tokOp && t.text == ";" {
		p.next()
		return nil
	}
	if t.nl || t.kind == tokEOF || (t.kind == tokOp && t.text == "}") {
		return nil
	}
	if err := p.fail(t.pos, "expected ; or a new line but found %s", describe(t)); err != nil {
		return err
	}
	// What can start a statement is read as the next one, the rest of the line left out
	if t.kind == tokOp && t.text != "{" {
		p.next()
		p.skip(false)
	}
	return nil
}

func (p *parser) importDecl() (*importDecl, error) {
	start := p.next()
	imp := &importDecl{pos: start.pos}
	if p.peek().kind == tokIdent {
		n, err := p.name("a name to import")
		if err != nil {
			return imp, err
		}
		imp.names = append(imp.names, importName{pos: n.pos, namePos: -1, name: "default", alias: n.text})
		if !p.isOp(",") {
			return p.importFrom(imp)
		}
		p.next()
	}
	if _, err := p.op("{"); err != nil {
		return imp, err
	}
	for !p.isOp("}") {
		n, err := p.name("a name to import")
		if err != nil {
			return imp, err
		}
		in := importName{pos: n.pos, namePos: n.pos, name: n.text, alias: n.text}
		if p.isWord("as") {
			p.next()
			a, err := p.name("a name after as")
			if err != nil {
				return imp, err
			}
			in.pos, in.alias = a.pos, a.text
		}
		imp.names = append(imp.names, in)
		if !p.isOp(",") {
			break
		}
		p.next()
	}
	if _, err := p.op("}"); err != nil {
		return imp, err
	}
	if len(imp.names) == 0 {
		if err := p.fail(start.pos, "import names nothing"); err != nil {
			return nil, err
		}
	}
	return p.importFrom(imp)
}

func (p *parser) importFrom(imp *importDecl) (*importDecl, error) {
	if _, err := p.word("from"); err != nil {
		return imp, err
	}
	from := p.peek()
	if from.kind != tokString {
		return imp, compileErr(from.pos, "expected the module's name in quotes but found %s", describe(from))
	}
	p.next()
	imp.from, imp.fromPos = from.text, from.pos
	return imp, p.end()
}

func (p *parser) decl() (*decl, error) {
	d := &decl{start: p.peek().pos}
	doc := p.docBefore(p.peek().pos)
	if p.isWord("import") {
		return nil, compileErr(p.peek().pos, "imports come before everything else")
	}
	if p.isWord("export") {
		p.next()
		d.exported = true
		if p.isWord("default") {
			p.next()
			d.isDefault = true
			if !p.isWord("class") {
				if err := p.fail(p.peek().pos, "only a class can be the default export"); err != nil {
					return nil, err
				}
				d.isDefault = false
			}
		}
	}
	native := false
	if p.isWord("native") {
		t := p.next()
		if !p.native {
			return nil, compileErr(t.pos, "only the host's modules declare native code")
		}
		native = true
	}
	isError := false
	if p.isWord("error") && p.at+1 < len(p.toks) && p.toks[p.at+1].kind == tokIdent && p.toks[p.at+1].text == "class" {
		p.next()
		isError = true
	}
	async := false
	if p.isWord("async") && p.at+1 < len(p.toks) && p.toks[p.at+1].kind == tokIdent && p.toks[p.at+1].text == "function" {
		t := p.next()
		if native {
			return nil, compileErr(t.pos, "a native function isn't async: it returns a Promise the host settles")
		}
		async = true
	}
	t := p.peek()
	if tags, ok := p.signalAhead(); ok {
		if p.native {
			return nil, compileErr(t.pos, "a host module declares no signals: scripts do")
		}
		if native || isError || async {
			return nil, compileErr(t.pos, "a signal is only a signal: signal Name(params)")
		}
		c, err := p.signalDecl(tags)
		if err != nil {
			return nil, err
		}
		d.class = c
		d.class.doc = doc
		d.end = p.lastEnd()
		return d, nil
	}
	// A host module is a definition file: it declares, and the host's code does the rest
	if p.native && !native && !p.isWord("interface") && !p.isWord("type") {
		return nil, compileErr(t.pos, "a host module is a definition file: interfaces, types, and native classes and functions only")
	}
	errs := len(p.errs)
	var err error
	switch {
	case p.isWord("class"):
		d.class, err = p.classDecl(native)
		if d.class != nil {
			d.class.isError = isError
		}
	case native && !p.isWord("function"):
		return nil, compileErr(t.pos, "expected class or function after native")
	case p.isWord("interface"):
		d.iface, err = p.interfaceDecl()
	case p.isWord("type"):
		d.alias, err = p.aliasDecl()
	case p.isWord("function"):
		d.native = native
		d.fn, err = p.function(native)
		if d.fn != nil {
			d.fn.async = async
		}
	case p.isWord("const"):
		d.konst, err = p.constDecl()
	case p.isWord("let"):
		if err := p.fail(t.pos, "a module can't have variables; use const, or a field of a class"); err != nil {
			return nil, err
		}
		d.konst, err = p.constDecl()
	default:
		p.probed = p.probed || p.isWord(probeName)
		return nil, compileErr(t.pos, "expected a declaration (class, interface, type, function or const) but found %s", describe(t))
	}
	if err != nil {
		return nil, err
	}
	d.end = p.lastEnd()
	broken := len(p.errs) > errs
	switch {
	case d.class != nil:
		d.class.doc, d.class.broken = doc, broken
	case d.iface != nil:
		d.iface.doc = doc
	case d.alias != nil:
		d.alias.doc = doc
	case d.fn != nil:
		d.fn.doc, d.fn.broken = doc, broken
	case d.konst != nil:
		d.konst.doc = doc
	}
	return d, nil
}

// signalAhead reports whether a signal's declaration comes next, with the words before signal: tags signal
// Name(.
func (p *parser) signalAhead() ([]string, bool) {
	var tags []string
	for i := p.at; i+2 < len(p.toks); i++ {
		t := p.toks[i]
		if t.kind != tokIdent {
			return nil, false
		}
		next, after := p.toks[i+1], p.toks[i+2]
		if t.text == "signal" && next.kind == tokIdent && after.kind == tokOp && after.text == "(" {
			return tags, true
		}
		if keywords[t.text] {
			return nil, false
		}
		tags = append(tags, t.text)
	}
	return nil, false
}

// signalDecl parses tags signal Name(params) into the class it stands for: each parameter a readonly field,
// set by the constructor.
func (p *parser) signalDecl(tags []string) (*classDecl, error) {
	for range tags {
		p.next()
	}
	p.next() // signal
	errs := len(p.errs)
	n, err := p.name("the signal's name")
	if err != nil {
		return nil, err
	}
	params, err := p.params(false)
	if err != nil {
		return nil, err
	}
	c := &classDecl{pos: n.pos, name: n.text, signal: true, tags: tags, broken: len(p.errs) > errs}
	body := &blockStmt{stmtBase: stmtBase{pos: n.pos}}
	for _, pd := range params {
		if pd.optional || pd.rest {
			if err := p.fail(pd.pos, "every part of a signal is given: %s can't be left out", pd.name); err != nil {
				return nil, err
			}
		}
		c.fields = append(c.fields, &fieldDecl{pos: pd.pos, name: pd.name, typ: pd.typ, readonly: true, end: pd.pos + len(pd.name)})
		body.stmts = append(body.stmts, &assignStmt{stmtBase: stmtBase{pos: pd.pos}, op: "=",
			target: &memberNode{scriptExpr: scriptExpr{pos: pd.pos}, x: &thisNode{scriptExpr{pos: pd.pos}}, name: pd.name},
			value:  &nameNode{name: pd.name, pos: pd.pos}})
	}
	c.ctor = &funcDecl{pos: n.pos, name: "constructor", params: params, body: body, end: p.lastEnd()}
	return c, p.end()
}

func (p *parser) aliasDecl() (*aliasDecl, error) {
	p.next()
	n, err := p.declName("the type's name")
	if err != nil {
		return nil, err
	}
	if err := p.need("="); err != nil {
		return nil, err
	}
	typ, err := p.typeExpr()
	if err != nil {
		return nil, err
	}
	return &aliasDecl{pos: n.pos, name: n.text, typ: typ}, p.end()
}

func (p *parser) constDecl() (*constDecl, error) {
	p.next()
	n, err := p.declName("the constant's name")
	if err != nil {
		return nil, err
	}
	c := &constDecl{pos: n.pos, name: n.text}
	if p.isOp(":") {
		p.next()
		if c.typ, err = p.typeExpr(); err != nil {
			return nil, err
		}
	}
	if !p.isOp("=") {
		t := p.peek()
		c.init = &badNode{scriptExpr{t.pos}}
		if err := p.fail(t.pos, "a const needs a value"); err != nil {
			return nil, err
		}
		return c, p.end()
	}
	p.next()
	if c.init, err = p.cond(); err != nil {
		return nil, err
	}
	return c, p.end()
}

// typeList parses names of classes or interfaces separated by commas.
func (p *parser) typeList() ([]*typeExpr, error) {
	var out []*typeExpr
	for {
		t, err := p.typeExpr()
		if err != nil {
			return nil, err
		}
		out = append(out, t)
		if !p.isOp(",") {
			return out, nil
		}
		p.next()
	}
}

func (p *parser) classDecl(native bool) (*classDecl, error) {
	head := p.next()
	indent := p.indent(head.pos)
	n, err := p.declName("the class's name")
	if err != nil {
		return nil, err
	}
	c := &classDecl{pos: n.pos, name: n.text, native: native}
	if p.isOp("<") {
		if !native {
			if err := p.fail(p.peek().pos, "a class takes no types: only the host's do"); err != nil {
				return nil, err
			}
		}
		p.next()
		t, err := p.name("the type parameter's name")
		if err != nil {
			return nil, err
		}
		if native {
			c.param = t.text
		}
		if err := p.need(">"); err != nil {
			return nil, err
		}
	}
	if p.isWord("extends") {
		p.next()
		if c.extends, err = p.typeExpr(); err != nil {
			return nil, err
		}
	}
	if p.isWord("implements") {
		p.next()
		if c.implements, err = p.typeList(); err != nil {
			return nil, err
		}
	}
	if !p.isOp("{") && p.tolerant {
		p.skipTo("{")
	}
	open := p.peek().pos
	if err := p.need("{"); err != nil {
		return nil, err
	}
	if p.tolerant && p.missing > 0 {
		open = n.pos
	}
	for {
		done, err := p.closed(open, indent, "the class has no closing }")
		if err != nil {
			return nil, err
		}
		if done {
			c.end = p.lastEnd()
			return c, nil
		}
		if p.isOp(";") {
			p.next()
			continue
		}
		at := p.at
		p.begin()
		if err := p.classMember(c, native); err != nil {
			if !p.tolerant {
				return nil, err
			}
			p.note(err)
			c.unread = true
			p.skip(true)
		}
		if p.at == at {
			p.next()
		}
	}
}

// classMember parses one field, method or the constructor of c.
func (p *parser) classMember(c *classDecl, native bool) error {
	doc := p.docBefore(p.peek().pos)
	errs := len(p.errs)
	var private, readonly bool
	for p.isWord("private") || p.isWord("readonly") {
		if p.next().text == "private" {
			private = true
		} else {
			readonly = true
		}
	}
	async := false
	if p.isWord("async") && p.at+2 < len(p.toks) && p.toks[p.at+1].kind == tokIdent &&
		p.toks[p.at+2].kind == tokOp && p.toks[p.at+2].text == "(" {
		t := p.next()
		if native {
			return compileErr(t.pos, "a native method isn't async: it returns a Promise the host settles")
		}
		if p.isWord("constructor") {
			if err := p.fail(t.pos, "a constructor can't be async"); err != nil {
				return err
			}
		} else {
			async = true
		}
	}
	if p.isWord("constructor") {
		t := p.next()
		if c.ctor != nil {
			if err := p.fail(t.pos, "the class already has a constructor"); err != nil {
				return err
			}
		}
		if private || readonly {
			if err := p.fail(t.pos, "a constructor can't be private or readonly"); err != nil {
				return err
			}
		}
		ctor, err := p.funcRest(t, native)
		if err != nil {
			return err
		}
		if ctor.result != nil {
			if err := p.fail(ctor.result.pos, "a constructor returns nothing"); err != nil {
				return err
			}
			ctor.result = nil
		}
		ctor.doc, ctor.end, ctor.broken = doc, p.lastEnd(), len(p.errs) > errs
		if c.ctor == nil {
			c.ctor = ctor
		}
		return nil
	}
	n, err := p.name("a field or method")
	if err != nil {
		return err
	}
	if p.isOp("(") {
		if readonly {
			if err := p.fail(n.pos, "a method can't be readonly"); err != nil {
				return err
			}
		}
		m, err := p.funcRest(n, native)
		if err != nil {
			return err
		}
		m.private, m.async, m.doc, m.end = private, async, doc, p.lastEnd()
		m.broken = len(p.errs) > errs
		c.methods = append(c.methods, m)
		return nil
	}
	f, err := p.fieldRest(n, private, readonly)
	if err != nil {
		return err
	}
	if native && f.init != nil {
		return compileErr(f.pos, "a native class's fields come from the host")
	}
	f.doc, f.end = doc, p.lastEnd()
	// A name alone is no field yet, but where the cursor is it is a place to complete
	if f.typ != nil || f.init != nil || f.name == probeName {
		c.fields = append(c.fields, f)
	} else {
		c.unread = true
	}
	return nil
}

func (p *parser) fieldRest(n token, private, readonly bool) (*fieldDecl, error) {
	f := &fieldDecl{pos: n.pos, name: n.text, private: private, readonly: readonly}
	if p.isOp("?") {
		if err := p.fail(p.peek().pos, "fields can't be optional: every field has a value (its type's zero value when not given one)"); err != nil {
			return nil, err
		}
		p.next()
	}
	var err error
	if p.isOp(":") {
		p.next()
		if f.typ, err = p.typeExpr(); err != nil {
			return nil, err
		}
	}
	if p.isOp("=") {
		p.next()
		if f.init, err = p.cond(); err != nil {
			return nil, err
		}
	}
	if f.typ == nil && f.init == nil {
		if err := p.fail(n.pos, "the field %s needs a type or a value", n.text); err != nil {
			return nil, err
		}
	}
	return f, p.end()
}

func (p *parser) function(native bool) (*funcDecl, error) {
	p.next()
	n, err := p.declName("the function's name")
	if err != nil {
		return nil, err
	}
	return p.funcRest(n, native)
}

// funcRest parses a function's params, result and body after its name. Native functions end with ; instead of
// a body.
func (p *parser) funcRest(n token, native bool) (*funcDecl, error) {
	f := &funcDecl{pos: n.pos, name: n.text}
	errs := len(p.errs)
	var err error
	if f.params, err = p.params(native); err != nil {
		return nil, err
	}
	f.unread = len(p.errs) > errs
	if p.isOp(":") {
		p.next()
		if f.result, err = p.typeExpr(); err != nil {
			return nil, err
		}
		if f.result.name == "void" && f.result.dims == 0 {
			f.result = nil
		}
	}
	if native {
		return f, p.end()
	}
	if !p.isOp("{") {
		if err := p.fail(p.peek().pos, "expected { but found %s", describe(p.peek())); err != nil {
			return nil, err
		}
		f.broken = true
	}
	f.body, err = p.blockAt(p.indent(n.pos), false)
	return f, err
}

func (p *parser) params(native bool) ([]paramDecl, error) {
	if err := p.need("("); err != nil {
		return nil, err
	}
	var out []paramDecl
	for !p.isOp(")") && !p.cut() {
		rest := p.isOp("...")
		if rest {
			if t := p.next(); !native {
				if err := p.fail(t.pos, "a function takes no rest of arguments: take an array"); err != nil {
					return nil, err
				}
				rest = false
			}
		}
		n, err := p.name("a parameter")
		if err != nil {
			return out, p.paramsEnd(err)
		}
		if len(out) > 0 && out[len(out)-1].rest {
			return nil, compileErr(n.pos, "nothing follows the rest of the arguments")
		}
		optional := p.isOp("?")
		if optional {
			p.next()
		} else if len(out) > 0 && out[len(out)-1].optional {
			if err := p.fail(n.pos, "the parameter %s follows an optional one, so it must be optional too", n.text); err != nil {
				return nil, err
			}
			optional = true
		}
		typ := &typeExpr{pos: n.pos}
		if p.isOp(":") {
			p.next()
			if typ, err = p.typeExpr(); err != nil {
				return nil, err
			}
		} else if err := p.fail(p.peek().pos, "the parameter %s needs a type", n.text); err != nil {
			return nil, err
		}
		out = append(out, paramDecl{pos: n.pos, name: n.text, typ: typ, optional: optional, rest: rest})
		if !p.isOp(",") {
			break
		}
		p.next()
	}
	if _, err := p.op(")"); err != nil {
		return out, p.paramsEnd(err)
	}
	return out, nil
}

// paramsEnd goes on after parameters that can't be read: at what follows their ), or at the function's body.
func (p *parser) paramsEnd(err error) error {
	if !p.tolerant {
		return err
	}
	p.note(err)
	if p.skipTo(")") {
		p.next()
	} else {
		p.skipTo("{")
	}
	return nil
}

func (p *parser) interfaceDecl() (*interfaceDecl, error) {
	head := p.next()
	indent := p.indent(head.pos)
	n, err := p.declName("the interface's name")
	if err != nil {
		return nil, err
	}
	d := &interfaceDecl{pos: n.pos, name: n.text}
	if p.isOp("<") {
		p.next()
		for {
			t, err := p.name("the type parameter's name")
			if err != nil {
				return nil, err
			}
			tp := typeParam{pos: t.pos, name: t.text}
			if p.isWord("extends") {
				p.next()
				if tp.bound, err = p.typeExpr(); err != nil {
					return nil, err
				}
			}
			d.params = append(d.params, tp)
			if !p.isOp(",") {
				break
			}
			p.next()
		}
		if err := p.need(">"); err != nil {
			return nil, err
		}
	}
	if p.isWord("extends") {
		p.next()
		if d.extends, err = p.typeList(); err != nil {
			return nil, err
		}
	}
	if !p.isOp("{") && p.tolerant {
		p.skipTo("{")
	}
	open := p.peek().pos
	if err := p.need("{"); err != nil {
		return nil, err
	}
	if p.tolerant && p.missing > 0 {
		open = n.pos
	}
	for {
		done, err := p.closed(open, indent, "the interface has no closing }")
		if err != nil {
			return nil, err
		}
		if done {
			return d, nil
		}
		if p.isOp(";") || p.isOp(",") {
			p.next()
			continue
		}
		at := p.at
		p.begin()
		if err := p.interfaceMember(d); err != nil {
			if !p.tolerant {
				return nil, err
			}
			p.note(err)
			p.skip(true)
		}
		if p.at == at {
			p.next()
		}
	}
}

// interfaceMember parses one field or method of d.
func (p *parser) interfaceMember(d *interfaceDecl) error {
	doc := p.docBefore(p.peek().pos)
	readonly := false
	if p.isWord("readonly") {
		p.next()
		readonly = true
	}
	n, err := p.name("a field or method")
	if err != nil {
		return err
	}
	optional := false
	if p.isOp("?") {
		p.next()
		optional = true
	}
	if p.isOp("(") {
		if readonly {
			if err := p.fail(n.pos, "a method can't be readonly"); err != nil {
				return err
			}
		}
		m := &funcDecl{pos: n.pos, name: n.text, optional: optional, doc: doc}
		if m.params, err = p.params(false); err != nil {
			return err
		}
		if p.isOp(":") {
			p.next()
			if m.result, err = p.typeExpr(); err != nil {
				return err
			}
			if m.result.name == "void" && m.result.dims == 0 {
				m.result = nil
			}
		}
		m.end = p.lastEnd()
		d.methods = append(d.methods, m)
	} else {
		if optional {
			if err := p.fail(n.pos, "fields can't be optional: every field has a value"); err != nil {
				return err
			}
		}
		if _, err := p.op(":"); err != nil {
			return err
		}
		typ, err := p.typeExpr()
		if err != nil {
			return err
		}
		d.fields = append(d.fields, &fieldDecl{pos: n.pos, name: n.text, typ: typ, readonly: readonly, doc: doc, end: p.lastEnd()})
	}
	if t := p.peek(); t.kind == tokOp && (t.text == ";" || t.text == ",") {
		p.next()
	} else if !t.nl && t.kind != tokEOF && !(t.kind == tokOp && t.text == "}") {
		return compileErr(t.pos, "expected ; or a new line but found %s", describe(t))
	}
	return nil
}

// block parses the statements between { and }, of the statement that starts at pos.
func (p *parser) block(pos int) (*blockStmt, error) {
	return p.blockAt(p.indent(pos), true)
}

// blockAt parses the statements between { and }, of code whose first line has this indentation. A { that is missing
// while the parser goes on is taken as written when the next line is indented deeper; else the block is empty, or
// with single, the one statement that follows on the line.
func (p *parser) blockAt(indent int, single bool) (*blockStmt, error) {
	open := p.peek()
	b := &blockStmt{stmtBase: stmtBase{open.pos}}
	if _, err := p.op("{"); err != nil {
		if !p.tolerant {
			return nil, err
		}
		p.note(err)
		switch {
		case p.stray > 0 && open.nl && p.indent(open.pos) > indent:
		case single && !open.nl && open.kind != tokEOF && !p.isOp(")", "]", "}", ";"):
			s, err := p.stmt()
			if err != nil {
				return nil, err
			}
			b.add(s, open.pos, p.lastEnd())
			return b, nil
		default:
			return b, nil
		}
	}
	if err := p.enter(open.pos); err != nil {
		return nil, err
	}
	defer p.leave()
	saved := p.stmtIndent
	defer func() { p.stmtIndent = saved }()
	for {
		done, err := p.closed(open.pos, indent, "the block has no closing }")
		if err != nil {
			return nil, err
		}
		if done {
			b.end = p.lastEnd()
			return b, nil
		}
		if p.isOp(";") {
			p.next()
			continue
		}
		at, start := p.at, p.peek().pos
		p.begin()
		s, err := p.stmt()
		if err != nil {
			if !p.tolerant {
				return nil, err
			}
			p.note(err)
			p.skip(true)
		} else {
			b.add(s, start, p.lastEnd())
		}
		if p.at == at {
			p.next()
		}
	}
}

func (p *parser) stmt() (stmt, error) {
	t := p.peek()
	if t.kind == tokOp && t.text == "{" {
		return p.block(t.pos)
	}
	if t.kind == tokIdent {
		switch t.text {
		case "let", "const":
			s, err := p.letStmt()
			if err != nil {
				return nil, err
			}
			return s, p.end()
		case "if":
			return p.ifStmt()
		case "while":
			p.next()
			cond, err := p.parenCond()
			if err != nil {
				return nil, err
			}
			body, err := p.block(t.pos)
			if err != nil {
				return nil, err
			}
			return &whileStmt{stmtBase{t.pos}, cond, body}, nil
		case "for":
			return p.forStmt()
		case "break":
			p.next()
			return &breakStmt{stmtBase{t.pos}}, p.end()
		case "continue":
			p.next()
			return &continueStmt{stmtBase{t.pos}}, p.end()
		case "return":
			p.next()
			r := &returnStmt{stmtBase: stmtBase{t.pos}}
			if n := p.peek(); !n.nl && n.kind != tokEOF && !(n.kind == tokOp && (n.text == ";" || n.text == "}")) {
				v, err := p.cond()
				if err != nil {
					return nil, err
				}
				r.value = v
			}
			return r, p.end()
		case "function", "class", "interface", "type", "import", "export":
			return nil, compileErr(t.pos, "%s only goes at the top of a module", t.text)
		}
	}
	s, err := p.simpleStmt()
	if err != nil {
		return nil, err
	}
	return s, p.end()
}

// parenCond parses ( cond ).
func (p *parser) parenCond() (node, error) {
	if err := p.need("("); err != nil {
		return nil, err
	}
	c, err := p.cond()
	if err != nil {
		return nil, err
	}
	if _, err = p.op(")"); err != nil && p.tolerant {
		p.note(err)
		if p.skipTo(")") {
			p.next()
		} else {
			p.skipTo("{")
		}
		return c, nil
	}
	return c, err
}

func (p *parser) letStmt() (*letStmt, error) {
	kw := p.next()
	if p.isOp("[") {
		return p.destructure(kw)
	}
	n, err := p.declName("a variable's name")
	if err != nil {
		return nil, err
	}
	s := &letStmt{stmtBase: stmtBase{n.pos}, name: n.text, constant: kw.text == "const"}
	if p.isOp(":") {
		p.next()
		if s.typ, err = p.typeExpr(); err != nil {
			return nil, err
		}
	}
	if p.isOp("=") {
		p.next()
		if s.init, err = p.cond(); err != nil {
			return nil, err
		}
	}
	if s.init == nil {
		var err error
		if s.constant {
			err = p.fail(n.pos, "a const needs a value")
		} else if s.typ == nil {
			err = p.fail(n.pos, "the variable %s needs a type or a value", n.text)
		}
		if err != nil {
			return nil, err
		}
		if s.typ == nil {
			s.init = &badNode{scriptExpr{n.pos}}
		}
	}
	return s, nil
}

// destructure parses the rest of const [v, err] = cond, after the keyword.
func (p *parser) destructure(kw token) (*letStmt, error) {
	open := p.next()
	s := &letStmt{stmtBase: stmtBase{open.pos}, constant: kw.text == "const"}
	for {
		n, err := p.name("a variable's name")
		if err != nil {
			return nil, err
		}
		s.names = append(s.names, n.text)
		s.namePos = append(s.namePos, n.pos)
		if !p.isOp(",") {
			break
		}
		p.next()
	}
	if err := p.need("]"); err != nil {
		return nil, err
	}
	if err := p.need("="); err != nil {
		return nil, err
	}
	var err error
	s.init, err = p.cond()
	return s, err
}

// simpleStmt parses an assignment, an increment or an expression statement.
func (p *parser) simpleStmt() (stmt, error) {
	if p.isOp("++", "--") {
		op := p.next()
		target, err := p.postfix()
		if err != nil {
			return nil, err
		}
		return &assignStmt{stmtBase{op.pos}, target, op.text, nil}, nil
	}
	start := p.peek().pos
	x, err := p.cond()
	if err != nil {
		return nil, err
	}
	switch {
	case p.isOp("=", "+=", "-=", "*=", "/=", "%="):
		op := p.next()
		v, err := p.cond()
		if err != nil {
			return nil, err
		}
		return &assignStmt{stmtBase{op.pos}, x, op.text, v}, nil
	case p.isOp("++", "--"):
		op := p.next()
		return &assignStmt{stmtBase{op.pos}, x, op.text, nil}, nil
	}
	return &exprStmt{stmtBase{start}, x}, nil
}

func (p *parser) ifStmt() (stmt, error) {
	t := p.next()
	cond, err := p.parenCond()
	if err != nil {
		return nil, err
	}
	then, err := p.block(t.pos)
	if err != nil {
		return nil, err
	}
	s := &ifStmt{stmtBase{t.pos}, cond, then, nil}
	if p.isWord("else") {
		p.next()
		if p.isWord("if") {
			if s.els, err = p.ifStmt(); err != nil {
				return nil, err
			}
		} else if s.els, err = p.block(t.pos); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (p *parser) forStmt() (stmt, error) {
	t := p.next()
	if err := p.need("("); err != nil {
		return nil, err
	}
	// for (let|const name of iter)
	if (p.isWord("let") || p.isWord("const")) && p.at+2 < len(p.toks) && p.toks[p.at+1].kind == tokIdent &&
		p.toks[p.at+2].kind == tokIdent && p.toks[p.at+2].text == "of" {
		kw := p.next()
		n := p.next()
		p.next()
		iter, err := p.cond()
		if err != nil {
			return nil, err
		}
		if err := p.forEnd(); err != nil {
			return nil, err
		}
		body, err := p.block(t.pos)
		if err != nil {
			return nil, err
		}
		if keywords[n.text] {
			if err := p.fail(n.pos, "expected a variable's name but found %s", describe(n)); err != nil {
				return nil, err
			}
			n.text = noName
		}
		return &forOfStmt{stmtBase{n.pos}, n.text, kw.text == "const", iter, body}, nil
	}
	s := &forStmt{stmtBase: stmtBase{t.pos}}
	var err error
	if !p.isOp(";") {
		if p.isWord("let") || p.isWord("const") {
			s.init, err = p.letStmt()
		} else {
			s.init, err = p.simpleStmt()
		}
		if err != nil {
			return nil, err
		}
	}
	if err := p.need(";"); err != nil {
		return nil, err
	}
	if !p.isOp(";") {
		if s.cond, err = p.cond(); err != nil {
			return nil, err
		}
	}
	if err := p.need(";"); err != nil {
		return nil, err
	}
	if !p.isOp(")") {
		if s.step, err = p.simpleStmt(); err != nil {
			return nil, err
		}
	}
	if err := p.forEnd(); err != nil {
		return nil, err
	}
	if s.body, err = p.block(t.pos); err != nil {
		return nil, err
	}
	return s, nil
}

// forEnd reads the ) of a for loop's header.
func (p *parser) forEnd() error {
	_, err := p.op(")")
	if err == nil || !p.tolerant {
		return err
	}
	p.note(err)
	if p.skipTo(")") {
		p.next()
	} else {
		p.skipTo("{")
	}
	return nil
}

// lastEnd is the byte offset after the last token read.
func (p *parser) lastEnd() int {
	if p.at == 0 {
		return 0
	}
	return p.toks[p.at-1].end
}

// docBefore is the doc comment right above the token at pos: the comments that end just before it (with nothing
// but one line break between) and the comments right above those, without their markers.
func (p *parser) docBefore(pos int) string {
	i := sort.Search(len(p.comments), func(i int) bool { return p.comments[i].end > pos }) - 1
	var lines []string
	for next := pos; i >= 0; i-- {
		c := p.comments[i]
		gap := p.src[c.end:next]
		if strings.TrimSpace(gap) != "" || strings.Count(gap, "\n") > 1 {
			break
		}
		// A comment at the end of a line of code belongs to that code, not to what follows
		lineStart := strings.LastIndexByte(p.src[:c.start], '\n') + 1
		if strings.TrimSpace(p.src[lineStart:c.start]) != "" {
			break
		}
		lines = append([]string{commentText(c.text)}, lines...)
		next = c.start
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// commentText strips a comment's markers: //, /*, */, /** and the * that starts a line of a block comment.
func commentText(c string) string {
	if strings.HasPrefix(c, "//") {
		return strings.TrimSpace(strings.TrimPrefix(c, "//"))
	}
	c = strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(c, "/*"), "*"), "*/")
	lines := strings.Split(c, "\n")
	for i, l := range lines {
		l = strings.TrimSpace(l)
		lines[i] = strings.TrimSpace(strings.TrimPrefix(l, "*"))
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}
