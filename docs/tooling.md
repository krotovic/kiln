# Tooling

What an editor or a language server needs from the language: analysis, completion, signature help, formatting and
renames.

The language's tools (`language`: `analysis.go`, `complete.go`, `format.go`) answer questions about
source that is being written. They share the checker with `CompileScript`, so they see exactly what compiling sees,
and an editor, a build step and the servers running scripts agree on every script.

- **`Analyze(entry, src, opts)`** loads and checks a script like `CompileScript` (or, with a host module's name as the
  entry, that module's definition file on its own), but goes on past errors, syntax errors too (below), and records
  every name occurrence as a `Ref`: its range, kind (local, parameter, field, method, function, class, interface, type,
  constant, module, built-in), whether it is read-only, its type or signature as hover shows it, its doc comment, its
  `Signature` (for calls), and its definition `Location`: in a script, or in a host module's definition file (none for
  the standard library and the built-in members). `At(module, offset)` finds the name at a position, `References(def)`
  every occurrence of what is declared there, and `Symbols(module)` the outline: classes with their fields, methods and
  constructor, interfaces, functions, types and constants. **`AnalyzeAll(entries, src, opts)`** does it for many
  scripts at once, checking each module once; an editor keeps one for everything it has.
- **Broken code** (`recover.go`). Compiling stops at the first syntax error. For the tools the parser notes it (the
  first of each line), puts a hole where something is missing (an expression, a type or a member still to be written),
  and goes on with the next statement, member or declaration. Something missing at the end of a line is reported there,
  not where the next one starts. When a script has more `{` than `}` or the other way round, its indentation says where
  a block was meant to end, so a brace that is missing or too many doesn't take the rest of the file along. Names that
  may only be missing because their declaration can't be read are not reported as unknown.
- **Warnings** (`problems.go`) are diagnostics with the `Severity` `warning`; compiling never makes them, and they
  never stop a script: variables, parameters and imports nothing uses, variables that are set and never read, and code
  that never runs (these have `Unused` set, for editors to fade them). A name that starts with `_` may be unused, and
  so may the parameters of a method that an interface, a base class or a subclass has too, and those of an empty body.
  Functions with syntax errors get none for their variables.
- **Quick fixes** are the `Fixes` of a diagnostic, each a title and its `Edit`s: names close to a misspelled one, the
  import of an unknown name that another module or the host exports (never from a module that imports this one), a
  missing `this.` or `new`, a field added to a class of the scripts, a bracket missing at the end of a line, the missing members of an interface written out (with the imports their types need), and
  the removal of what is unused. Imports need every module analysed, so they come from `AnalyzeAll`.
- **Doc comments** are the `//` lines or `/* */` block right above a declaration (no blank line between), each on a
  line of its own, without their markers: `/** A bell. */`. A comment at the end of a line of code belongs to that
  code.
- **Import aliases** count as declared where they are imported: renaming `B` in `import { A as B }` renames the
  module's uses of `B`, and renaming `A` renames `A` in the import.
- **`Complete(module, src, opts, offset)`** puts a probe name in place of the word at the cursor and checks the module;
  the checker, meeting the probe, records what could go there: after a dot, the members the code may use (private ones
  only inside their class, no optional interface methods; arrays', maps' and strings' built-ins); for a name, the
  variables in scope, the module's constants, functions and classes, the standard library and keywords; for a type, the
  types; after `new`, the classes; in a class's body, the methods and fields its interfaces and base class have and it
  doesn't, written out, and the words members start with; between declarations, the words that start one. In an
  import's `{ }` it offers the module's exports, and in its quotes the module names the `Source` lists (`Lister`) and
  the host modules. Comments, texts, numbers and places for a new name get nothing. `Insert` is what picking one
  writes, when that isn't its name: a call with the cursor (`$0`) at its first argument, or a whole method.
- **`CompleteAt`** also says what kind of `Place` it is, and `Analysis.Importable(module, place)` lists what other
  modules and the host export that fits there once imported; `NewImporter(id, text).Import(from, name)` is the edit that
  imports it, into the braces of the import there is or as a new line.
- **`SignatureAt(module, src, opts, offset)`** finds the innermost `(` still open at the cursor, the function, method
  or constructor before it, and the argument the cursor is in (counting commas).
- **`Format(src)`** rewrites a module in one style: two spaces of indentation per open bracket, the line breaks as
  written (at most one blank line in a row), spaces around binary operators and after commas, colons and keywords, none
  inside brackets, around dots, after unary operators (unless the next is one too: `- -x` never becomes `--x`) or in
  `Map<K, V>`. Comments stay where they are; the tokens never change; formatting formatted source changes nothing.
  Source that doesn't lex is refused; `Parses(src)` says whether the rest of its syntax is right, which an editor asks
  before it formats, as brackets that don't match say nothing about how deep a line is.
- **`ValidName(name)`** says whether a rename may use a name, and **`RenameConflict(def)`** why a field or method can't
  be renamed on its own: it overrides a base class's member or a subclass overrides it, it implements a member of an
  interface its class names in `implements` (the host's `Behaviour` too, whose methods the host calls by name), or, for
  an interface's member, a class implementing the interface has it, or another interface extends it. Renaming one of
  them would break the others; classes that satisfy an interface without naming it aren't seen.

## Tests

The cases in `testdata/tools/*.txt` (`TestToolCases`; hover with doc comments,
  line and block; definitions across modules, of import aliases and module names, none for host modules; references of
  fields and classes across modules; the outline; names from a module that doesn't parse; refs kept
  past an error; completions after a dot (private members only inside the class, no optional interface methods, the
  host's classes, arrays' built-ins), while typing a name, before code on the same line, names in scope, at a
  statement's start, types, an import's names, the host module's names, module names in quotes; signature help in a
  call, an unclosed call, a constructor, the standard library and a built-in method, and none outside a call; a
  trailing comment of the line above not taken as a doc comment; the host's declarations defined in its definition
  file; host modules analysed on their own (refs, outline) and refused when they hold anything but declarations; what
  can be renamed alone: a plain method, but not one that overrides, is overridden, implements an interface's (the
  host's `Behaviour` too), an interface member a class implements, or one another interface extends) and
  `testdata/format/*.txt` (`TestFormatCases`; spacing and indentation, comments and blank lines, optional methods,
  unary operators and arrays, unary operators never joining into longer ones, continuation lines, unlexable source
  refused; each idempotent with its tokens unchanged); `ValidName`. `TestBrokenCode` breaks every line of a
  script of every kind of code in seven ways (half of it left, a member still to be named, a text or a call left open,
  its braces gone, one `}` too many, an unknown character) and wants every other line's declarations found, most names
  known and at most two syntax errors. `broken.txt` has completions, signatures, references and the outline in and
  around code that is half written, and `problems.txt` the warnings and every quick fix. In a tools case, `‸` in a module marks the cursor
  and the sections say what to expect there: `-- hover --` (the detail, then the doc), `-- definition --`
  (`module:line:col` or `none`), `-- completions --` (lines `+ label` that must be offered and `- label` that
  mustn't), `-- signature --` (`label @ active parameter` or `none`), `-- references --`, `-- symbols --` (the
  outline), `-- diagnostics --` (`warning` before a warning) and `-- fix: <title> --` (the module once that fix is
  made, or `none`). A format case has `-- in --` and `-- want --` (or `error`); every case also checks
  that formatting again changes nothing and keeps the tokens.
