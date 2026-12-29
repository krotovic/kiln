package language

import (
	"encoding/json"

	"github.com/krotovic/kiln/wasm"
)

// A script compiled for debugging (ScriptOptions.Debug) tells its host about every statement before it runs, while
// the host has its $debug global (exported as __debug) on: it puts this and the function's variables into the
// debug slots and calls the import stop with the function, the statement's position and how deep the call is; a
// call that begins does so too, with -1 - its position, before it has any variables. The
// host may keep the call there for as long as it likes, and knows every variable of every call that is under way
// from the last statement each of them told about. While $debug is off, a statement costs one more check.
//
// The names behind the numbers are in a section of their own, alo.debug.

// debugSection is the custom section with a debug build's names.
const debugSection = "alo.debug"

// debugGlobal is the export the host switches the statements' calls on with.
const debugGlobal = "__debug"

// impStop is the import a statement calls while the host debugs: (func, pos, depth).
const impStop = "stop"

// debugMeta is what the section holds.
type debugMeta struct {
	// Slots is the address of the debug slots, 8 bytes each: this first, then the function's variables
	Slots int         `json:"slots"`
	Funcs []debugFunc `json:"funcs"`
}

type debugFunc struct {
	Name   string `json:"name"`
	Module int    `json:"module"`
	// Class is the class of this, -1 for a function without one
	Class int        `json:"class"`
	Vars  []debugVar `json:"vars"`
	// Stops are the positions of the statements, in the order they are written
	Stops []int32 `json:"stops"`
}

// debugVar is a variable: it is there from the statements after From to those before To, both a line and a column.
// One the script doesn't name has no name.
type debugVar struct {
	Name string   `json:"name"`
	Type typeMeta `json:"type"`
	From [2]int   `json:"from"`
	To   [2]int   `json:"to"`
}

// localVar is a variable as the checker met it: its name, and the byte offsets it is there between.
type localVar struct {
	name     string
	from, to int
}

// debugGen gathers what the section says while the functions are written.
type debugGen struct {
	meta debugMeta
	ids  map[*funcInfo]int
	seen []map[int32]bool
}

// setupDebug makes the global and the slots, and names the functions.
func (g *gen) setupDebug() {
	g.debug = &debugGen{ids: map[*funcInfo]int{}, meta: debugMeta{Funcs: []debugFunc{}}}
	g.globals["debug"] = g.m.GlobalI32(true, 0)
	g.m.Export(debugGlobal, wasm.ExportGlobal, g.globals["debug"])
	most := 0
	add := func(fn *funcInfo, class int) {
		most = max(most, len(fn.locals))
		df := debugFunc{Name: fn.name, Module: g.modIdx[fn.mod], Class: class, Vars: []debugVar{}, Stops: []int32{}}
		for i, t := range fn.locals {
			v := debugVar{Type: g.typeMeta(t)}
			if i < len(fn.vars) {
				l := fn.vars[i]
				v.Name = l.name
				if l.from >= 0 {
					v.From[0], v.From[1] = fn.mod.lineCol(l.from)
				}
				v.To[0], v.To[1] = fn.mod.lineCol(l.to)
			}
			df.Vars = append(df.Vars, v)
		}
		g.debug.ids[fn] = len(g.debug.meta.Funcs)
		g.debug.meta.Funcs = append(g.debug.meta.Funcs, df)
		g.debug.seen = append(g.debug.seen, map[int32]bool{})
	}
	for _, m := range g.c.order {
		for _, d := range m.ast.decls {
			switch {
			case d.sym == nil:
			case d.fn != nil && !d.native:
				add(d.sym.fn, -1)
			case d.class != nil && !d.sym.class.native:
				ci := d.sym.class
				for _, md := range d.class.methods {
					if fn := ci.byDecl[md]; fn != nil {
						add(fn, g.classIdx[ci])
					}
				}
				add(ci.ctor, g.classIdx[ci])
			}
		}
	}
	g.debug.meta.Slots = int(g.addStatic(make([]byte, 8*(1+most))))
}

// writeDebug adds the section to the module.
func (g *gen) writeDebug() error {
	b, err := json.Marshal(g.debug.meta)
	if err != nil {
		return err
	}
	g.m.Custom(debugSection, b)
	return nil
}

// stop tells the host, while it debugs, that the statement at pos runs next.
func (fg *fgen) stop(pos int) {
	d := fg.g.debug
	if d == nil || fg.quiet || fg.fn == nil {
		return
	}
	f, id, at := fg.f, d.ids[fg.fn], fg.pos(pos)
	if !d.seen[id][at] {
		d.seen[id][at] = true
		d.meta.Funcs[id].Stops = append(d.meta.Funcs[id].Stops, at)
	}
	f.GlobalGet(fg.g.globals["debug"])
	f.If(wasm.Void)
	slot := uint32(d.meta.Slots)
	if fg.class != nil {
		f.I32Const(0).LocalGet(fg.self).I32Store(slot)
	}
	for i, l := range fg.slots {
		f.I32Const(0).LocalGet(l)
		store(f, fg.fn.locals[i], slot+uint32(8+8*i))
	}
	f.I32Const(int32(id)).I32Const(at).GlobalGet(fg.g.globals["depth"]).Call(fg.g.imports["imp_"+impStop])
	f.End()
}

// enter tells the host, while it debugs, that a call of fn begins.
func (g *gen) enter(f *wasm.Func, fn *funcInfo) {
	if g.debug == nil {
		return
	}
	f.GlobalGet(g.globals["debug"])
	f.If(wasm.Void)
	f.I32Const(int32(g.debug.ids[fn])).I32Const(-1 - g.pos(fn.mod, fn.pos)).GlobalGet(g.globals["depth"])
	f.Call(g.imports["imp_"+impStop])
	f.End()
}

// quietly writes the statements in a for loop's header, which don't stop: the loop itself does.
func (fg *fgen) quietly(code func()) {
	was := fg.quiet
	fg.quiet = true
	code()
	fg.quiet = was
}
