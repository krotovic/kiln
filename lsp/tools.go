package lsp

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode"

	"github.com/krotovic/kiln/language"
)

// all is the analysis of every script, stored and open, made once for each state of them.
func (ss *session) all() *language.Analysis {
	ss.wholeMu.Lock()
	defer ss.wholeMu.Unlock()
	version := ss.srv.opts.Scripts.Version()
	ss.mu.Lock()
	changes := ss.changes
	ss.mu.Unlock()
	if ss.whole == nil || ss.wholeChanges != changes || ss.wholeVersion != version {
		src := source{ss}
		ss.whole = language.AnalyzeAll(src.List(), src, ss.options())
		ss.wholeChanges, ss.wholeVersion = changes, version
	}
	return ss.whole
}

// analysis is the one module is in: every script's, or a host module's own.
func (ss *session) analysis(module string) *language.Analysis {
	if ss.host(module) != nil {
		return language.Analyze(module, source{ss}, ss.options())
	}
	return ss.all()
}

func (ss *session) convertDiagnostic(t *text, d language.Diagnostic) Diagnostic {
	start, end := t.word(t.lineCol(d.Line, d.Col))
	if d.Len > 0 {
		end = min(start+d.Len, len(t.src))
	}
	out := Diagnostic{Range: t.rangeOf(start, end), Severity: severityError, Source: ss.srv.opts.Scheme, Message: d.Msg}
	if d.Severity == language.SeverityWarning {
		out.Severity = severityWarning
	}
	if d.Unused {
		out.Tags = []int{tagUnnecessary}
	}
	for _, f := range d.Fixes {
		if edit, err := ss.workspaceEdit(f.Edits); err == nil {
			if out.Data == nil {
				out.Data = &DiagnosticData{}
			}
			out.Data.Fixes = append(out.Data.Fixes, QuickFix{f.Title, edit})
		}
	}
	return out
}

// workspaceEdit turns edits of scripts into the protocol's.
func (ss *session) workspaceEdit(edits []language.Edit) (WorkspaceEdit, error) {
	out := WorkspaceEdit{Changes: map[string][]TextEdit{}}
	texts := map[string]*text{}
	for _, e := range edits {
		t := texts[e.Module]
		if t == nil {
			var err error
			if t, err = ss.textOf(e.Module); err != nil {
				return out, err
			}
			texts[e.Module] = t
		}
		uri := ss.uriOf(e.Module)
		out.Changes[uri] = append(out.Changes[uri], TextEdit{Range: t.rangeOf(e.Start, e.End), NewText: e.Text})
	}
	return out, nil
}

// codeAction lists the quick fixes of the problems in a range.
func (ss *session) codeAction(raw json.RawMessage) (any, error) {
	var p struct {
		TextDocument TextDocumentIdentifier `json:"textDocument"`
		Range        Range                  `json:"range"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, invalidParams(err)
	}
	id, err := ss.moduleOf(p.TextDocument.URI)
	if err != nil {
		return nil, err
	}
	t, err := ss.textOf(id)
	if err != nil {
		return nil, err
	}
	from, to := t.offset(p.Range.Start), t.offset(p.Range.End)
	actions := []CodeAction{}
	for _, d := range ss.analysis(id).Diagnostics {
		if d.Module != id || len(d.Fixes) == 0 {
			continue
		}
		diag := ss.convertDiagnostic(t, d)
		if t.offset(diag.Range.End) < from || t.offset(diag.Range.Start) > to {
			continue
		}
		for i, f := range diag.Data.Fixes {
			actions = append(actions, CodeAction{Title: f.Title, Kind: "quickfix", Diagnostics: []Diagnostic{diag}, IsPreferred: i == 0, Edit: f.Edit})
		}
	}
	return actions, nil
}

// The semantic tokens' types and modifiers, by their numbers in the answer.
var (
	tokenTypes = []string{"class", "interface", "type", "parameter", "variable", "property", "function", "method", "namespace"}
	tokenKinds = map[language.RefKind]int{
		language.RefClass: 0, language.RefInterface: 1, language.RefType: 2, language.RefParameter: 3, language.RefLocal: 4,
		language.RefConstant: 4, language.RefField: 5, language.RefFunction: 6, language.RefMethod: 7,
	}
	tokenModifiers = []string{"declaration", "readonly", "defaultLibrary", "static"}
)

const (
	modDeclaration = 1 << iota
	modReadonly
	modLibrary
	modStatic
)

// semanticTokens says what every name of a document is: its lines and columns each as steps from the one before, its
// length, its type and its modifiers (defaultLibrary for the host's names and the standard library's, static for a
// module's constants).
func (ss *session) semanticTokens(raw json.RawMessage) (any, error) {
	id, t, err := ss.document(raw)
	if err != nil {
		return nil, err
	}
	data := []int{}
	var last Position
	for _, r := range ss.analysis(id).Refs(id) {
		kind, ok := tokenKinds[r.Kind]
		mods := 0
		if r.Kind == language.RefBuiltin {
			ok, mods = true, modLibrary
			switch {
			case strings.HasPrefix(r.Detail, "(property)"):
				kind = 5
			case strings.HasPrefix(r.Detail, "(method)"):
				kind = 7
			default:
				kind = 6
			}
		}
		if !ok || r.End > len(t.src) {
			continue
		}
		if r.Decl {
			mods |= modDeclaration
		}
		if r.ReadOnly {
			mods |= modReadonly
		}
		if r.Kind == language.RefConstant {
			mods |= modStatic | modReadonly
		}
		if r.Def != nil && ss.host(r.Def.Module) != nil {
			mods |= modLibrary
		}
		p, end := t.position(r.Start), t.position(r.End)
		if p.Line != end.Line {
			continue
		}
		step := Position{Line: p.Line - last.Line, Character: p.Character}
		if step.Line == 0 {
			step.Character -= last.Character
		}
		data = append(data, step.Line, step.Character, end.Character-p.Character, kind, mods)
		last = p
	}
	return map[string]any{"data": data}, nil
}

// document reads the params of a request about a whole document.
func (ss *session) document(raw json.RawMessage) (string, *text, error) {
	var p struct {
		TextDocument TextDocumentIdentifier `json:"textDocument"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return "", nil, invalidParams(err)
	}
	id, err := ss.moduleOf(p.TextDocument.URI)
	if err != nil {
		return "", nil, err
	}
	t, err := ss.textOf(id)
	return id, t, err
}

// documentHighlight lists the occurrences of the name at a position in its own document.
func (ss *session) documentHighlight(raw json.RawMessage) (any, error) {
	var p TextDocumentPositionParams
	ref, t, ok, err := ss.refAt(raw, &p)
	if err != nil || !ok || ref.Def == nil {
		return []DocumentHighlight{}, err
	}
	out := []DocumentHighlight{}
	for _, r := range ss.analysis(ref.Module).Refs(ref.Module) {
		if r.Def != nil && *r.Def == *ref.Def {
			out = append(out, DocumentHighlight{Range: t.rangeOf(r.Start, r.End), Kind: 1})
		}
	}
	return out, nil
}

// maxSymbols is how many names workspaceSymbol answers with.
const maxSymbols = 200

// workspaceSymbol finds the names scripts and the host's modules declare by letters of them, the best matches first:
// the whole name, its start, the starts of its words (gE for groundEnergy), a part, and letters in between.
func (ss *session) workspaceSymbol(raw json.RawMessage) (any, error) {
	var p struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, invalidParams(err)
	}
	type hit struct {
		rank int
		host bool
		sym  SymbolInformation
	}
	var hits []hit
	add := func(module string, syms []language.Symbol) {
		var t *text
		var visit func(syms []language.Symbol, in string)
		visit = func(syms []language.Symbol, in string) {
			for _, s := range syms {
				if rank := match(s.Name, p.Query); rank >= 0 && s.Name != "constructor" {
					if t == nil {
						var err error
						if t, err = ss.textOf(module); err != nil {
							return
						}
					}
					hits = append(hits, hit{rank, ss.host(module) != nil, SymbolInformation{Name: s.Name, Kind: symbolKinds[s.Kind],
						ContainerName: in, Location: Location{URI: ss.uriOf(module), Range: t.rangeOf(s.NameAt.Start, s.NameAt.End)}}})
				}
				visit(s.Children, s.Name)
			}
		}
		visit(syms, "")
	}
	a := ss.all()
	for _, id := range a.Modules {
		add(id, a.Symbols(id))
	}
	for _, h := range ss.srv.opts.Hosts {
		add(h.Name, language.Analyze(h.Name, source{ss}, ss.options()).Symbols(h.Name))
	}
	sort.SliceStable(hits, func(i, j int) bool {
		a, b := hits[i], hits[j]
		switch {
		case a.rank != b.rank:
			return a.rank < b.rank
		case a.host != b.host:
			return b.host
		case len(a.sym.Name) != len(b.sym.Name):
			return len(a.sym.Name) < len(b.sym.Name)
		}
		return a.sym.Name < b.sym.Name
	})
	out := []SymbolInformation{}
	for _, h := range hits[:min(len(hits), maxSymbols)] {
		out = append(out, h.sym)
	}
	return out, nil
}

// match says how well query fits name (0 best), or -1 when it doesn't.
func match(name, query string) int {
	n, q := strings.ToLower(name), strings.ToLower(query)
	switch {
	case n == q:
		return 0
	case strings.HasPrefix(n, q):
		return 1
	case strings.HasPrefix(initials(name), q):
		return 2
	case strings.Contains(n, q):
		return 3
	}
	rest := q
	for i := 0; i < len(n) && rest != ""; i++ {
		if n[i] == rest[0] {
			rest = rest[1:]
		}
	}
	if rest != "" || n == "" || n[0] != q[0] {
		return -1
	}
	return 4
}

// initials are the first letters of a name's words, in lower case.
func initials(name string) string {
	var b strings.Builder
	before := '_'
	for _, r := range name {
		if r != '_' && (before == '_' || (unicode.IsUpper(r) && !unicode.IsUpper(before))) {
			b.WriteRune(unicode.ToLower(r))
		}
		before = r
	}
	return b.String()
}

// completion lists what fits at a position: what the script has, then what an import would bring, which picking adds.
func (ss *session) completion(raw json.RawMessage) (any, error) {
	var p TextDocumentPositionParams
	id, t, off, err := ss.at(raw, &p)
	if err != nil {
		return nil, err
	}
	items := []CompletionItem{}
	add := func(c language.Completion) *CompletionItem {
		kind := completionKinds[c.Kind]
		if c.Kind == language.RefBuiltin && strings.Contains(c.Detail, "(") {
			kind = completionFunction
			if strings.HasPrefix(c.Detail, "(method)") {
				kind = completionMethod
			} else if strings.HasPrefix(c.Detail, "(property)") {
				kind = completionProperty
			}
		}
		item := CompletionItem{Label: c.Label, Kind: kind, Detail: c.Detail, SortText: fmt.Sprintf("%04d", len(items))}
		if c.Doc != "" {
			item.Documentation = &MarkupContent{Kind: "markdown", Value: c.Doc}
		}
		if c.Insert != "" {
			item.InsertText, item.InsertTextFormat = c.Insert, 2
		}
		items = append(items, item)
		return &items[len(items)-1]
	}
	here, place := language.CompleteAt(id, source{ss}, ss.options(), off)
	for _, c := range here {
		add(c)
	}
	if place != language.PlaceOther && ss.host(id) == nil {
		edits := language.NewImporter(id, t.src)
		for _, c := range ss.all().Importable(id, place) {
			e := edits.Import(c.From, c.Label)
			item := add(c)
			item.LabelDetails = &LabelDetails{Description: c.From}
			item.AdditionalTextEdits = []TextEdit{{Range: t.rangeOf(e.Start, e.End), NewText: e.Text}}
		}
	}
	return CompletionList{Items: items}, nil
}
