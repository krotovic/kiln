package language

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/krotovic/kiln/wasm"
)

// What the runtimes' tests stop: debugMain imports debugLib. Tests find lines by their text.
const debugMain = `
import { half } from "script/lib"
import { later } from "test"
class Item {
  name: string
  next: Item = null
  constructor(name: string) { this.name = name }
}
export default class Hero {
  pace = 4.5
  private hop = -1
  title = "a \"hero\""
  bag: Item[] = []
  words: Map<string, number> = new Map<string, number>()
  jump(dt: number): number {
    let y = 0
    if (this.hop < 0) {
      this.hop = 0
    }
    this.hop = this.hop + dt
    const t = half(this.hop) + this.lift(2)
    for (let i = 0; i < 3; i++) {
      const y = i * 10
      this.pace += y
    }
    y = t
    return y
  }
  private lift(n: number): number {
    const up = n * 2
    return up
  }
  fill(): void {
    this.bag.push(new Item("sword"), new Item("shield"))
    this.bag[0].next = this.bag[1]
    this.words.set("one", 1)
    for (const it of this.bag) {
      this.title = it.name
    }
    this.title = "full"
  }
  async wait(n: number): Promise<number> {
    const before = n + 1
    const [got, err] = await later(before)
    const after = got + n
    return after
  }
  broken(): void {
    const none: Item = null
    this.title = none.name
  }
}`

const debugLib = `
export function half(x: number): number {
  const h = x / 2
  return h
}`

func readDebug(t *testing.T, s *Script) *debugMeta {
	t.Helper()
	raw, ok := wasm.CustomSection(s.Module(), debugSection)
	if !ok {
		t.Fatal("a debug build without its section")
	}
	meta := &debugMeta{}
	if err := json.Unmarshal(raw, meta); err != nil {
		t.Fatal(err)
	}
	return meta
}

func TestADebugBuildNamesItsFunctionsAndVariables(t *testing.T) {
	compile := func(debug bool) *Script {
		s, diags := CompileScript("script/main", MapSource{"script/main": debugMain, "script/lib": debugLib},
			ScriptOptions{Hosts: []*HostModule{probeHost}, Debug: debug})
		if len(diags) > 0 {
			t.Fatal(DiagnosticsError(diags))
		}
		return s
	}
	plain := compile(false)
	if _, ok := wasm.CustomSection(plain.Module(), debugSection); ok {
		t.Fatal("a script that isn't for debugging has the section")
	}
	s := compile(true)
	meta := readDebug(t, s)
	lines := strings.Split(debugMain, "\n")
	line := func(text string) int {
		for i, l := range lines {
			if strings.Contains(l, text) {
				return i + 1
			}
		}
		t.Fatalf("no line with %q", text)
		return 0
	}
	var jump *debugFunc
	for i := range meta.Funcs {
		if meta.Funcs[i].Name == "jump" {
			jump = &meta.Funcs[i]
		}
	}
	if jump == nil || s.meta.Modules[jump.Module] != "script/main" || s.meta.Classes[jump.Class].Name != "Hero" {
		t.Fatalf("jump = %+v", jump)
	}
	names := make([]string, len(jump.Vars))
	for i, v := range jump.Vars {
		names[i] = v.Name + ":" + v.Type.Name
	}
	if got := strings.Join(names, " "); got != "dt:number y:number t:number i:number y:number" {
		t.Fatalf("the variables are %s", got)
	}
	inner := jump.Vars[4]
	if inner.From[0] != line("const y = i") || inner.To[0] != line("    y = t")-1 {
		t.Fatalf("the inner y is there from %v to %v", inner.From, inner.To)
	}
	var stops []int
	for _, p := range jump.Stops {
		_, l, _ := s.meta.position(p)
		stops = append(stops, l)
	}
	first := line("let y = 0")
	want := []int{first, first + 1, first + 2, first + 4, first + 5, first + 6, first + 7, first + 8, first + 10, first + 11}
	if len(stops) != len(want) {
		t.Fatalf("it stops at the lines %v, want %v", stops, want)
	}
	for i := range want {
		if stops[i] != want[i] {
			t.Fatalf("it stops at the lines %v, want %v", stops, want)
		}
	}
}

func TestADebugBuildRunsAsAnyScript(t *testing.T) {
	s, diags := CompileScript("script/main", MapSource{"script/main": debugMain, "script/lib": debugLib},
		ScriptOptions{Hosts: []*HostModule{probeHost}, Debug: true})
	if len(diags) > 0 {
		t.Fatal(DiagnosticsError(diags))
	}
	in := newMain(t, s, &caseData{})
	if got, err := in.Call("jump", Num(0.5)); err != nil || got != Num(4.25) {
		t.Fatalf("jump = %v, %v", got, err)
	}
	if _, err := in.Call("broken"); err == nil || !strings.Contains(err.Error(), "name of null") {
		t.Fatalf("broken = %v", err)
	}
}

func TestADebugBuildOfABrokenScriptIsItsErrors(t *testing.T) {
	_, diags := CompileScript("script/main", MapSource{"script/main": "export default class A { f(): void { const x = } }"},
		ScriptOptions{Debug: true})
	if len(diags) == 0 {
		t.Fatal("a broken script compiled")
	}
}
