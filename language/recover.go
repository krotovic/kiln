package language

import "strings"

// recovery is how a parser goes on after a syntax error. Compiling stops at the first one; tools read code that is
// being written, so for them (tolerant) the parser notes the error, puts a hole (badNode, a type without a name, a
// member without one) where something is missing, and reads on.
//
// Code that lacks a } or has one too many would take everything after it along. Its indentation says where a block
// was meant to end, and is believed only when the braces don't match up.
type recovery struct {
	tolerant bool
	errs     []*Error
	// stmtIndent is the indentation of the statement or declaration being read: a line that starts no deeper
	// doesn't continue it
	stmtIndent int
	stmtAt     int // its first token
	// missing and stray are how many } the module has too few or too many, less those found
	missing, stray int
	// unread says that a declaration or import couldn't be read, so names may be missing because of it
	unread bool
	// probed says that the completion probe stands where a declaration would start
	probed bool
	// errLines are the lines errors are on (by their start), each reported once
	errLines map[int]bool
}

// badNode stands for an expression that is missing or can't be read.
type badNode struct{ scriptExpr }

// noName is the name of a declaration whose name is still missing.
const noName = "?"

// parseTolerant reads a script module for a tool: as much of it as can be read, and its syntax errors, one a line.
func parseTolerant(src string, limits ScriptLimits) (*moduleAST, []*Error) {
	if len(src) > limits.MaxSource {
		return nil, []*Error{compileErr(0, "longer than %d bytes", limits.MaxSource)}
	}
	toks, comments, errs := lexTolerant(src)
	p := &parser{toks: toks, script: true, src: src, comments: comments,
		limits: Limits{MaxDepth: limits.MaxNesting, MaxNodes: int(^uint(0) >> 1), MaxString: limits.MaxString}}
	p.tolerant, p.errLines = true, map[int]bool{}
	for _, e := range errs {
		p.note(e)
	}
	open := 0
	for _, t := range toks {
		if t.kind == tokOp && t.text == "{" {
			open++
		} else if t.kind == tokOp && t.text == "}" {
			open--
		}
	}
	p.missing, p.stray = max(open, 0), max(-open, 0)
	m := &moduleAST{}
	for p.peek().kind != tokEOF {
		at := p.at
		p.begin()
		var err error
		if p.isWord("import") {
			if len(m.decls) > 0 {
				_ = p.fail(p.peek().pos, "imports come before everything else")
			}
			var imp *importDecl
			if imp, err = p.importDecl(); imp != nil {
				imp.end = p.lastEnd()
				m.imports = append(m.imports, imp)
			}
		} else {
			var d *decl
			if d, err = p.decl(); d != nil {
				m.decls = append(m.decls, d)
			}
		}
		if err != nil {
			p.note(err)
		}
		if err != nil || p.at == at {
			p.unread = true
			p.skipDecl(p.at == at)
		}
	}
	m.probed, m.unread = p.probed, p.unread
	return m, p.errs
}

// fail is a syntax error: the error itself where the parser stops at it, or nil once it is noted and the parser goes
// on.
func (p *parser) fail(pos int, format string, args ...any) error {
	err := compileErr(pos, format, args...)
	if !p.tolerant {
		return err
	}
	p.note(err)
	return nil
}

// note keeps an error, the first of its line. Something missing at the end of a line is found at the start of the
// next; it is reported where it belongs.
func (p *parser) note(err error) {
	e, ok := err.(*Error)
	if !ok {
		return
	}
	if t := p.peek(); t.pos == e.Pos-1 && (t.nl || t.kind == tokEOF) && p.at > 0 {
		msg, _, _ := strings.Cut(e.Msg, " but found ")
		e = &Error{Pos: p.toks[p.at-1].end, Msg: msg}
	}
	line := strings.LastIndexByte(p.src[:min(e.Pos-1, len(p.src))], '\n')
	if p.errLines[line] {
		return
	}
	p.errLines[line] = true
	p.errs = append(p.errs, e)
}

// back puts the token just read back.
func (p *parser) back() { p.at-- }

// indent is the indentation of the line pos is on.
func (p *parser) indent(pos int) int {
	start := strings.LastIndexByte(p.src[:pos], '\n') + 1
	i := start
	for i < len(p.src) && (p.src[i] == ' ' || p.src[i] == '\t') {
		i++
	}
	return i - start
}

// begin starts a statement, declaration or member at the next token.
func (p *parser) begin() {
	if p.tolerant {
		p.stmtIndent, p.stmtAt = p.indent(p.peek().pos), p.at
	}
}

// cut reports whether the next token starts a line that doesn't belong to the statement being read, so what the
// statement still needs is missing.
func (p *parser) cut() bool {
	if !p.tolerant || p.at == p.stmtAt {
		return false
	}
	t := p.peek()
	if t.kind == tokEOF {
		return true
	}
	return t.nl && !(t.kind == tokOp && strings.Contains(")]}", t.text)) && p.indent(t.pos) <= p.stmtIndent
}

// closed reports whether a block that started on a line with this indentation ends here, and reads its }. A } that
// is missing is an error with the message what, at the block's start.
func (p *parser) closed(open, indent int, what string) (bool, error) {
	for {
		t := p.peek()
		brace := t.kind == tokOp && t.text == "}"
		switch {
		case t.kind == tokEOF:
			return true, p.fail(open, "%s", what)
		case p.missing > 0 && t.nl && (p.indent(t.pos) < indent || (!brace && p.indent(t.pos) == indent)):
			p.missing--
			return true, p.fail(open, "%s", what)
		case brace && p.stray > 0 && t.nl && (p.indent(t.pos) > indent || p.goesOn(indent)):
			_ = p.fail(t.pos, "unexpected %s", describe(t))
			p.next()
			p.stray--
			continue
		case brace:
			p.next()
			return true, nil
		}
		return false, nil
	}
}

// goesOn reports whether the line after the } at the cursor is indented as if the block with this indentation went on.
func (p *parser) goesOn(indent int) bool {
	t := p.toks[p.at+1]
	return t.kind != tokEOF && t.nl && p.indent(t.pos) > indent
}

// skip leaves out tokens up to the next line outside braces, or the } around them; always at least one with force.
func (p *parser) skip(force bool) {
	depth := 0
	for first := force; p.peek().kind != tokEOF; first = false {
		t := p.peek()
		if !first && t.nl && (depth <= 0 || (p.missing > 0 && p.indent(t.pos) <= p.stmtIndent)) {
			return
		}
		if t.kind == tokOp {
			switch t.text {
			case "{":
				depth++
			case "}":
				if depth == 0 {
					return
				}
				depth--
				if depth == 0 && p.missing > 0 && p.indent(t.pos) < p.stmtIndent {
					return
				}
			case ";":
				if depth == 0 {
					p.next()
					return
				}
			}
		}
		p.next()
	}
}

// skipDecl leaves out tokens up to the next declaration; always at least one with force.
func (p *parser) skipDecl(force bool) {
	depth := 0
	for first := force; p.peek().kind != tokEOF; first = false {
		t := p.peek()
		if !first && t.nl && (depth <= 0 || p.indent(t.pos) == 0) && declStart(t) {
			return
		}
		if t.kind == tokOp && t.text == "{" {
			depth++
		} else if t.kind == tokOp && t.text == "}" {
			depth--
		}
		p.next()
	}
}

func declStart(t token) bool {
	if t.kind != tokIdent {
		return false
	}
	switch t.text {
	case "import", "export", "class", "interface", "type", "function", "const", "async", "error", "signal", probeName:
		return true
	}
	return false
}

// skipTo leaves out tokens of this line up to one of ops, and reports whether it found one.
func (p *parser) skipTo(ops ...string) bool {
	if p.peek().nl {
		return false
	}
	for i := p.at; i < len(p.toks); i++ {
		t := p.toks[i]
		if t.kind == tokEOF || (t.nl && i > p.at) {
			return false
		}
		if t.kind != tokOp {
			continue
		}
		for _, o := range ops {
			if t.text == o {
				p.at = i
				return true
			}
		}
	}
	return false
}

// need reads the operator o. Where it is missing and the parser goes on, it is read as if it were there.
func (p *parser) need(o string) error {
	if p.isOp(o) {
		p.next()
		return nil
	}
	t := p.peek()
	return p.fail(t.pos, "expected %s but found %s", o, describe(t))
}
