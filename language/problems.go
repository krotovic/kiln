package language

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// What the checker says about a script to the tools: errors as compiling has them, and beside them warnings and
// ways to put each right. Compiling makes none of these.

// Severity says how bad a diagnostic is.
type Severity string

const (
	// SeverityError stops the script from compiling; it is the zero value, as compiling reports nothing else
	SeverityError Severity = ""
	// SeverityWarning doesn't: the script runs, but something in it is likely a mistake or left over
	SeverityWarning Severity = "warning"
)

// Edit replaces a range of a module's source.
type Edit struct {
	Location
	Text string
}

// Fix is a change that puts a diagnostic right, as a menu names it.
type Fix struct {
	Title string
	Edits []Edit
}

// maxToolDiagnostics is how many problems of one module a tool is told.
const maxToolDiagnostics = 200

// problems is what the checker keeps while it checks for a tool.
type problems struct {
	// syntax holds the lines with syntax errors, by module: what else is wrong there likely follows from them
	syntax map[*moduleInfo]map[int]bool
	count  map[string]int
	// unknown are names nothing declares, whose fixes need every module checked
	unknown []unknownName
	params  []unusedParam
}

type unknownName struct {
	diag int
	m    *moduleInfo
	name string
	want func(*symbol) bool
}

type unusedParam struct {
	fn   *funcInfo
	l    *local
	name string
}

// report adds a problem at pos, of length bytes (0: the word there). It gives its number, or -1 when it isn't kept.
func (c *checker) report(m *moduleInfo, pos, length int, sev Severity, msg string) int {
	line, col := m.lineCol(pos)
	if c.rec == nil {
		if len(c.diags) >= maxDiagnostics {
			return -1
		}
	} else {
		if c.found.count == nil {
			c.found.count = map[string]int{}
		}
		if c.found.syntax[m][line] || c.found.count[m.id] >= maxToolDiagnostics {
			return -1
		}
		c.found.count[m.id]++
	}
	c.diags = append(c.diags, Diagnostic{Module: m.id, Line: line, Col: col, Msg: msg, Severity: sev, Len: length})
	return len(c.diags) - 1
}

// syntaxErrors reports what the tolerant parser found.
// missing is what to add for the errors that say so.
var missing = map[string]string{
	"expected )": ")", "expected , or )": ")", "expected ]": "]", "expected , or ]": "]", "expected :": ":", "expected =>": " =>",
}

func (c *checker) syntaxErrors(m *moduleInfo, errs []*Error) {
	lines := map[int]bool{}
	for _, e := range errs {
		n := len(c.diags)
		c.compileError(m, e)
		// What is missing at the end of a line can be put there
		if one, ok := missing[e.Msg]; ok && len(c.diags) > n {
			c.fix(n, Fix{Title: "Add " + one, Edits: []Edit{m.edit(e.Pos, e.Pos, one)}})
		}
		line, _ := m.lineCol(e.Pos - 1)
		lines[line] = true
	}
	if c.found.syntax == nil {
		c.found.syntax = map[*moduleInfo]map[int]bool{}
	}
	c.found.syntax[m] = lines
	m.broken = len(errs) > 0
}

func (m *moduleInfo) edit(start, end int, text string) Edit {
	return Edit{Location{Module: m.id, Start: start, End: end}, text}
}

// fix adds ways to put problem i right.
func (c *checker) fix(i int, fixes ...Fix) {
	if i >= 0 && c.rec != nil {
		c.diags[i].Fixes = append(c.diags[i].Fixes, fixes...)
	}
}

// misspelled offers the names close to name, which stands at pos.
func (c *checker) misspelled(i int, m *moduleInfo, pos int, name string, names []string) {
	if i < 0 || c.rec == nil {
		return
	}
	for _, n := range closest(name, names) {
		c.fix(i, Fix{Title: "Change to " + n, Edits: []Edit{m.edit(pos, pos+len(name), n)}})
	}
}

// closest lists up to three of names that name may be a misspelling of, the likeliest first.
func closest(name string, names []string) []string {
	type near struct {
		name string
		d    int
	}
	limit := min(max(len(name)/3, 1), 3)
	var found []near
	seen := map[string]bool{name: true, probeName: true, noName: true}
	for _, n := range names {
		if seen[n] {
			continue
		}
		seen[n] = true
		d := distance(strings.ToLower(name), strings.ToLower(n))
		if d <= limit && d < len(n) {
			found = append(found, near{n, d})
		}
	}
	sort.SliceStable(found, func(i, j int) bool {
		if found[i].d != found[j].d {
			return found[i].d < found[j].d
		}
		return found[i].name < found[j].name
	})
	var out []string
	for _, f := range found[:min(len(found), 3)] {
		out = append(out, f.name)
	}
	return out
}

// distance is how many letters to add, leave out, change or swap with the next to turn a into b.
func distance(a, b string) int {
	prev2, prev := make([]int, len(b)+1), make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
			if i > 1 && j > 1 && a[i-1] == b[j-2] && a[i-2] == b[j-1] {
				cur[j] = min(cur[j], prev2[j-2]+1)
			}
		}
		prev2, prev = prev, cur
	}
	return prev[len(b)]
}

// Names a place may have, for misspellings.

func (fc *funcCtx) valueNames(want func(*symbol) bool, locals bool) []string {
	var out []string
	if locals {
		for i := len(fc.scopes) - 1; i >= 0; i-- {
			out = append(out, sortedKeys(fc.scopes[i])...)
		}
	}
	for _, n := range sortedKeys(fc.m.symbols) {
		if want(fc.m.symbols[n]) {
			out = append(out, n)
		}
	}
	return out
}

func isConst(s *symbol) bool { return s.kind == symConst }
func isFunc(s *symbol) bool  { return s.kind == symFunc }
func isType(s *symbol) bool {
	return s.kind == symClass || s.kind == symIface || s.kind == symAlias
}

// unreadMembers reports whether what t seems to lack may be a member that couldn't be read.
func (fc *funcCtx) unreadMembers(t *Type) bool {
	switch {
	case fc.c.rec == nil:
	case t.kind == tClass:
		for k := t.class; k != nil; k = k.super {
			if k.decl.unread {
				return true
			}
		}
	case t.kind == tIface:
		return t.iface.mod.broken
	}
	return false
}

// lacks reports that t has no field or method name, unless that may only be unread.
func (fc *funcCtx) lacks(pos int, name string, t *Type, methods bool, format string, args ...any) {
	if fc.unreadMembers(t) {
		return
	}
	i := fc.c.report(fc.m, pos, 0, SeverityError, sprintf(format, args...))
	fc.unknownMember(i, pos, name, t, methods)
}

// unknownValue reports a name nothing declares, a variable, constant or function, unless that may only be unread. It
// offers ways to put it right: a member that lacks its this., a misspelling, an import.
func (fc *funcCtx) unknownValue(pos int, name, what string, call bool) {
	if (fc.m.ast != nil && fc.m.ast.unread) || (fc.fn != nil && fc.fn.decl != nil && fc.fn.decl.unread) {
		return
	}
	i := fc.c.report(fc.m, pos, 0, SeverityError, what+" "+name)
	if i < 0 || fc.c.rec == nil {
		return
	}
	if ci := fc.class; ci != nil && ((!call && ci.fieldByName[name] != nil) || (call && ci.methods[name] != nil)) {
		fc.c.fix(i, Fix{Title: "Write this." + name, Edits: []Edit{fc.m.edit(pos, pos, "this.")}})
	}
	want, names := isConst, []string(nil)
	if call {
		want, names = isFunc, sortedKeys(stdSigs)
	}
	fc.c.misspelled(i, fc.m, pos, name, append(fc.valueNames(want, !call), names...))
	fc.c.found.unknown = append(fc.c.found.unknown, unknownName{i, fc.m, name, want})
}

// unknownMember offers the members of t close to name.
func (fc *funcCtx) unknownMember(i, pos int, name string, t *Type, methods bool) {
	if i < 0 || fc.c.rec == nil {
		return
	}
	p := &probe{}
	p.members(fc, t)
	var names []string
	for _, c := range p.items {
		if (c.Kind == RefMethod || (c.Kind == RefBuiltin && strings.HasPrefix(c.Detail, "(method)"))) == methods {
			names = append(names, c.Label)
		}
	}
	fc.c.misspelled(i, fc.m, pos, name, names)
	if ci := t.class; t.kind == tClass && !methods && ci.decl.end > 0 && !ci.decl.native && !ci.decl.signal && fc.c.hosts[ci.mod.id] == nil {
		fc.lacking = &lackingField{i, ci, name}
		fc.c.fix(i, fc.lacking.fix("number = 0"))
	}
}

// lackingField is a field that a class of the scripts doesn't have.
type lackingField struct {
	diag int
	of   *classInfo
	name string
}

// fix adds the field after the others, as "type = value".
func (l *lackingField) fix(what string) Fix {
	d, m := l.of.decl, l.of.mod
	at, text := 0, "\n  "+l.name+": "+what
	if len(d.fields) > 0 {
		at = d.fields[len(d.fields)-1].end
	} else {
		at = d.pos + strings.IndexByte(m.src[d.pos:], '{') + 1
		if len(d.methods) > 0 || d.ctor != nil {
			text += "\n"
		}
	}
	return Fix{Title: "Add the field " + l.name + " to " + l.of.name, Edits: []Edit{m.edit(at, at, text)}}
}

// lackingIs says what the field that was just found missing is set to, so adding it gives it that type.
func (fc *funcCtx) lackingIs(t *Type) {
	l := fc.lacking
	fc.lacking = nil
	if l == nil || t == nil {
		return
	}
	zero := zeroText(t)
	switch t.kind {
	case tNumber, tString, tBool:
	case tClass:
		if t.class.name == "" || l.of.mod.symbols[t.class.name] == nil {
			return
		}
	default:
		return
	}
	fixes := fc.c.diags[l.diag].Fixes
	fixes[len(fixes)-1] = l.fix(t.String() + " = " + zero)
}

// rest checks the arguments of a call that isn't one, for the names in them.
func (fc *funcCtx) rest(args []node) (irExpr, *Type) {
	for _, a := range args {
		fc.expr(a, nil)
	}
	return bad, typInvalid
}

// finish adds what needs every module checked: imports for unknown names, and parameters no function of the same
// name takes a value for.
func (c *checker) finish() {
	for _, u := range c.found.unknown {
		for _, from := range c.exporting(u) {
			c.fix(u.diag, Fix{Title: fmt.Sprintf("Import %s from %q", u.name, from), Edits: []Edit{importEdit(u.m, from, u.name)}})
		}
	}
	if len(c.found.params) == 0 {
		return
	}
	// A method others have too takes the parameters it does because they do
	ifaceMethods := map[string]bool{}
	var classes []*classInfo
	for _, m := range c.modules {
		if m.ast == nil {
			continue
		}
		for _, d := range m.ast.decls {
			switch {
			case d.sym == nil:
			case d.iface != nil:
				for name := range d.sym.iface.methods {
					ifaceMethods[name] = true
				}
			case d.class != nil:
				classes = append(classes, d.sym.class)
			}
		}
	}
	for _, u := range c.found.params {
		if u.fn.owner != nil && u.fn.name != "constructor" {
			shared := ifaceMethods[u.fn.name] || (u.fn.owner.super != nil && u.fn.owner.super.methods[u.fn.name] != nil)
			for _, k := range classes {
				shared = shared || (k != u.fn.owner && k.isA(u.fn.owner) && ownMember(k, u.fn.name))
			}
			if shared {
				continue
			}
		}
		m := u.fn.mod
		i := c.report(m, u.l.pos, len(u.name), SeverityWarning, "the parameter "+u.name+" is never used")
		c.unused(i)
		c.fix(i, Fix{Title: "Rename to _" + u.name + ", for one that isn't needed", Edits: []Edit{m.edit(u.l.pos, u.l.pos, "_")}})
	}
}

func (c *checker) unused(i int) {
	if i >= 0 {
		c.diags[i].Unused = true
	}
}

// exporting lists the modules u's name can be imported from: those that export it and don't import u's module.
func (c *checker) exporting(u unknownName) []string {
	var out []string
	for _, name := range sortedKeys(c.hosts) {
		if h, _ := c.hosts[name].module(); h != nil {
			if s := h.exports[u.name]; s != nil && u.want(s) {
				out = append(out, name)
			}
		}
	}
	for _, id := range sortedKeys(c.modules) {
		m := c.modules[id]
		if m.host != nil || m == u.m {
			continue
		}
		if s := m.exports[u.name]; s != nil && s.kind != symInvalid && u.want(s) && !c.imports(m, u.m.id, map[string]bool{}) {
			out = append(out, id)
		}
	}
	return out
}

// imports reports whether m imports id, itself or through others.
func (c *checker) imports(m *moduleInfo, id string, seen map[string]bool) bool {
	if m == nil || seen[m.id] {
		return false
	}
	seen[m.id] = true
	for _, i := range m.imports {
		if i == id || c.imports(c.modules[i], id, seen) {
			return true
		}
	}
	return false
}

// importEdit imports name from a module: into the braces of the import there is, or as a new one after the others.
func importEdit(m *moduleInfo, from, name string) Edit {
	end := -1
	for _, imp := range m.ast.imports {
		end = max(end, imp.end)
		if imp.from != from || len(imp.names) == 0 {
			continue
		}
		last := imp.names[len(imp.names)-1]
		at := last.pos + len(last.alias)
		if last.namePos < 0 {
			return m.edit(at, at, ", { "+name+" }")
		}
		return m.edit(at, at, ", "+name)
	}
	line := fmt.Sprintf("import { %s } from %q\n", name, from)
	if end >= 0 {
		if i := strings.IndexByte(m.src[end:], '\n'); i >= 0 {
			return m.edit(end+i+1, end+i+1, line)
		}
		return m.edit(end, end, "\n"+strings.TrimSuffix(line, "\n"))
	}
	// The first import goes under the comment a script starts with, when that stands apart from what follows
	at := 0
	if _, comments, _ := lexTolerant(m.src); len(comments) > 0 && strings.TrimSpace(m.src[:comments[0].start]) == "" {
		last := comments[0]
		for _, k := range comments[1:] {
			if gap := m.src[last.end:k.start]; strings.TrimSpace(gap) != "" || strings.Count(gap, "\n") > 1 {
				break
			}
			last = k
		}
		rest := m.src[last.end:]
		if gap := rest[:len(rest)-len(strings.TrimLeft(rest, " \t\r\n"))]; strings.Count(gap, "\n") > 1 {
			at = last.end + strings.LastIndexByte(gap, '\n') + 1
		}
	}
	return m.edit(at, at, line+"\n")
}

// Importer says what importing a name changes in a script's text.
type Importer struct{ m *moduleInfo }

// NewImporter reads a script's text, for Import.
func NewImporter(id, text string) *Importer {
	m := newModule(id, text)
	m.ast, _ = parseTolerant(text, DefaultScriptLimits)
	if m.ast == nil {
		m.ast = &moduleAST{}
	}
	return &Importer{m}
}

// Import is the edit that imports name from a module.
func (i *Importer) Import(from, name string) Edit { return importEdit(i.m, from, name) }

// Parses says what is wrong with the syntax of a script first, or nil.
func Parses(src string) error {
	_, err := parseModule(src, DefaultScriptLimits, false)
	var e *Error
	if errors.As(err, &e) {
		line, _ := newModule("", src).lineCol(e.Pos - 1)
		return fmt.Errorf("line %d: %s", line, e.Msg)
	}
	return err
}

// unusedImports warns of the names m imports and never uses.
func (c *checker) unusedImports(m *moduleInfo) {
	if c.rec.probe != nil || m.host != nil {
		return
	}
	used := map[string]bool{}
	for _, r := range c.rec.refs[m.id] {
		switch r.Kind {
		case RefField, RefMethod, RefLocal, RefParameter, RefModule, RefBuiltin:
		default:
			if !r.Decl && !m.inImport(r.Start) {
				used[r.Name] = true
			}
		}
	}
	if m.broken {
		// What can't be read may use it
		toks, _, _ := lexTolerant(m.src)
		for _, t := range toks {
			if t.kind == tokIdent && !m.inImport(t.pos) {
				used[t.text] = true
			}
		}
	}
	type left struct {
		diag int
		fix  Fix
	}
	var all []left
	for _, imp := range m.ast.imports {
		gone := 0
		for _, n := range imp.names {
			if !used[n.alias] {
				gone++
			}
		}
		for k, n := range imp.names {
			sym := m.symbols[n.alias]
			if used[n.alias] || sym == nil || sym.kind == symInvalid {
				continue
			}
			i := c.report(m, n.pos, len(n.alias), SeverityWarning, n.alias+" is imported and never used")
			c.unused(i)
			f := Fix{Title: "Remove " + n.alias + " from the import"}
			if len(imp.names) == 1 {
				f = Fix{Title: "Remove the import", Edits: []Edit{m.wholeLines(imp.pos, imp.end)}}
			} else {
				f.Edits = []Edit{m.importName(imp, k)}
			}
			c.fix(i, f)
			if gone == len(imp.names) {
				f.Edits = []Edit{m.wholeLines(imp.pos, imp.end)}
			}
			all = append(all, left{i, f})
		}
	}
	if len(all) < 2 {
		return
	}
	clean := Fix{Title: "Remove all unused imports"}
	seen := map[int]bool{}
	for _, imp := range m.ast.imports {
		var keep []importName
		for _, n := range imp.names {
			if used[n.alias] || m.symbols[n.alias] == nil || m.symbols[n.alias].kind == symInvalid {
				keep = append(keep, n)
			}
		}
		if len(keep) == len(imp.names) || seen[imp.pos] {
			continue
		}
		seen[imp.pos] = true
		if len(keep) == 0 {
			clean.Edits = append(clean.Edits, m.wholeLines(imp.pos, imp.end))
			continue
		}
		clean.Edits = append(clean.Edits, m.edit(imp.pos, imp.end, importText(keep, imp.from)))
	}
	for _, l := range all {
		c.fix(l.diag, clean)
	}
}

func (m *moduleInfo) inImport(pos int) bool {
	for _, imp := range m.ast.imports {
		if pos >= imp.pos && pos < imp.end {
			return true
		}
	}
	return false
}

func importText(names []importName, from string) string {
	head, braces := "", []string{}
	for _, n := range names {
		switch {
		case n.namePos < 0:
			head = n.alias
		case n.name == n.alias:
			braces = append(braces, n.name)
		default:
			braces = append(braces, n.name+" as "+n.alias)
		}
	}
	if len(braces) > 0 {
		if head != "" {
			head += ", "
		}
		head += "{ " + strings.Join(braces, ", ") + " }"
	}
	return fmt.Sprintf("import %s from %q", head, from)
}

// importName leaves the k-th name out of an import of several.
func (m *moduleInfo) importName(imp *importDecl, k int) Edit {
	names := append(append([]importName{}, imp.names[:k]...), imp.names[k+1:]...)
	n := imp.names[k]
	start, end := n.pos, n.pos+len(n.alias)
	if n.namePos >= 0 {
		start = n.namePos
	}
	braced := func(i int) bool { return i >= 0 && i < len(imp.names) && imp.names[i].namePos >= 0 }
	switch {
	case n.namePos < 0 || (!braced(k-1) && !braced(k+1)):
		return m.edit(imp.pos, imp.end, importText(names, imp.from))
	case braced(k + 1):
		return m.edit(start, imp.names[k+1].namePos, "")
	default:
		prev := imp.names[k-1]
		return m.edit(prev.pos+len(prev.alias), end, "")
	}
}

// wholeLines leaves [start, end) out, and its lines where nothing else is on them.
func (m *moduleInfo) wholeLines(start, end int) Edit {
	s, e := start, end
	for s > 0 && (m.src[s-1] == ' ' || m.src[s-1] == '\t') {
		s--
	}
	for e < len(m.src) && (m.src[e] == ' ' || m.src[e] == '\t' || m.src[e] == '\r' || m.src[e] == ';') {
		e++
	}
	if (s == 0 || m.src[s-1] == '\n') && (e == len(m.src) || m.src[e] == '\n') {
		return m.edit(s, min(e+1, len(m.src)), "")
	}
	return m.edit(start, end, "")
}

// unusedLocals warns of the variables a function sets up and never reads. Names that start with _ say they may be.
func (fc *funcCtx) unusedLocals(broken bool) {
	if fc.c.rec == nil || fc.c.rec.probe != nil || broken || fc.m.host != nil {
		return
	}
	for _, d := range fc.declared {
		l, name := d.l, d.name
		if l.used || name == noName || strings.HasPrefix(name, "_") {
			continue
		}
		if l.param {
			if fc.fn != nil && fc.fn.decl != nil && fc.fn.decl.body != nil && len(fc.fn.decl.body.stmts) > 0 {
				fc.c.found.params = append(fc.c.found.params, unusedParam{fc.fn, l, name})
			}
			continue
		}
		msg := name + " is never used"
		if l.set {
			msg = name + " is set and never read"
		}
		i := fc.c.report(fc.m, l.pos, len(name), SeverityWarning, msg)
		fc.c.unused(i)
		if l.set || l.let == nil || l.at.end == 0 {
			continue
		}
		whole := fc.m.src[l.at.start:l.at.end]
		switch l.let.init.(type) {
		case *callNode, *methodCallNode, *superMethodNode, *awaitNode, *newNode:
			if eq := initStart(whole); eq > 0 {
				fc.c.fix(i, Fix{Title: "Remove " + name + " and keep the call", Edits: []Edit{fc.m.edit(l.at.start, l.at.start+eq, "")}})
			}
		default:
			if !strings.Contains(whole, "(") {
				fc.c.fix(i, Fix{Title: "Remove " + name, Edits: []Edit{fc.m.wholeLines(l.at.start, l.at.end)}})
			}
		}
	}
}

// initStart is where the value of a variable's declaration starts, or 0.
func initStart(src string) int {
	toks, _, _ := lexTolerant(src)
	for i, t := range toks {
		if t.kind == tokOp && t.text == "=" && i+1 < len(toks) {
			return toks[i+1].pos
		}
	}
	return 0
}

// neverRuns warns of the statements of b after its i-th, which never goes on to them.
func (fc *funcCtx) neverRuns(b *blockStmt, i int) {
	if fc.c.rec == nil || fc.c.rec.probe != nil || i+1 >= len(b.stmts) || len(b.spans) != len(b.stmts) {
		return
	}
	start, end := b.spans[i+1].start, b.spans[len(b.spans)-1].end
	d := fc.c.report(fc.m, start, end-start, SeverityWarning, "this never runs")
	fc.c.unused(d)
	fc.c.fix(d, Fix{Title: "Remove what never runs", Edits: []Edit{fc.m.wholeLines(start, end)}})
}

// lacking offers to write what ci lacks of the interface it.
func (c *checker) lacking(i int, ci *classInfo, it *ifaceInfo) {
	if i < 0 || c.rec == nil || ci.decl.end == 0 {
		return
	}
	var fields, methods []string
	for _, name := range it.order {
		if f := it.fields[name]; f != nil && ci.fieldByName[name] == nil && ci.methods[name] == nil {
			value := ""
			if v := zeroText(f.typ); v != "" {
				value = " = " + v
			}
			fields = append(fields, "  "+name+": "+f.typ.String()+value+"\n")
		}
		if f := it.methods[name]; f != nil && !f.optional && ci.fieldByName[name] == nil && ci.methods[name] == nil {
			methods = append(methods, "  "+strings.ReplaceAll(stub(f, zeroReturn(f)), "\n", "\n  ")+"\n")
		}
	}
	if len(fields)+len(methods) == 0 {
		return
	}
	what := "the missing members"
	if len(fields) == 0 {
		what = "the missing methods"
		if len(methods) == 1 {
			what = "the missing method"
		}
	}
	m := ci.mod
	close := ci.decl.end - 1
	at := close
	for at > 0 && strings.IndexByte(" \t\r\n", m.src[at-1]) >= 0 {
		at--
	}
	text := "\n" + strings.Join(fields, "")
	if len(ci.decl.fields)+len(ci.decl.methods) > 0 && len(fields) == 0 {
		text = "\n\n"
	} else if len(fields) > 0 && len(methods) > 0 {
		text += "\n"
	}
	text += strings.Join(methods, "\n")
	edits := []Edit{m.edit(at, close, text)}
	edits = append(edits, c.typeImports(m, it)...)
	c.fix(i, Fix{Title: "Write " + what + " of " + it.name, Edits: edits})
}

// typeImports imports the types the members of an interface name, where m doesn't have them yet.
func (c *checker) typeImports(m *moduleInfo, it *ifaceInfo) []Edit {
	need := map[string]string{}
	var visit func(t *Type)
	visit = func(t *Type) {
		if t == nil {
			return
		}
		name, mod := "", (*moduleInfo)(nil)
		switch t.kind {
		case tClass:
			name, mod = t.class.name, t.class.mod
			visit(t.of)
		case tIface:
			name, mod = t.iface.decl.name, t.iface.mod
			for _, a := range t.iface.args {
				visit(a)
			}
		default:
			visit(t.key)
			visit(t.elem)
		}
		if mod != nil && mod != m && t.class != signalBase && m.symbols[name] == nil && mod.exports[name] != nil {
			need[name] = mod.id
		}
	}
	for _, f := range it.fields {
		visit(f.typ)
	}
	for _, f := range it.methods {
		if !f.optional {
			visit(f.result)
			for _, p := range f.params {
				visit(p)
			}
		}
	}
	// The names of one module go into one edit
	var out []Edit
	byModule := map[string][]string{}
	for _, name := range sortedKeys(need) {
		byModule[need[name]] = append(byModule[need[name]], name)
	}
	for _, from := range sortedKeys(byModule) {
		out = append(out, importEdit(m, from, strings.Join(byModule[from], ", ")))
	}
	return out
}

// stub is a method written out with a body of one line.
func stub(f *funcInfo, body string) string {
	head := f.name + f.signature()
	if f.result.kind == tPromise {
		head = "async " + head
	}
	if body == "" {
		return head + " {\n}"
	}
	return head + " {\n  " + body + "\n}"
}

func zeroReturn(f *funcInfo) string {
	t := f.result
	if t.kind == tPromise {
		t = t.elem
	}
	if v := zeroText(t); v != "" {
		return "return " + v
	}
	return ""
}

func zeroText(t *Type) string {
	switch {
	case t.kind == tNumber:
		return "0"
	case t.kind == tString:
		return `""`
	case t.kind == tBool:
		return "false"
	case t.kind == tArray:
		return "[]"
	case t.isRef():
		return "null"
	}
	return ""
}
