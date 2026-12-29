//! Stopping scripts between their statements. A script compiled for debugging (`ScriptOptions.Debug`,
//! language/gen_debug.go) tells its [`Debugger`] about every statement before it runs, while the debugger is
//! watching. The debugger may keep the call there for as long as it likes, and looks around through the
//! [`Stand`] it is given: the calls that led there and their variables. Nothing of the script moves meanwhile.

use std::sync::Arc;

use serde::Deserialize;
use wasmtime::Caller;

use super::instance::{State, read_block, read_slot, read_string, u32_at};
use super::meta::{HEADER, ScriptMeta, TAG_CLASS, TypeMeta};
use super::{Error, ScriptInner};
use crate::expr::{self, FnEnv, Library, Limits, Scope};
use crate::gofmt::{format_number, quote};
use crate::value::{Repr, Value};

pub(crate) const DEBUG_SECTION: &str = "alo.debug";
/// The global the host switches the statements' calls on with.
pub(crate) const DEBUG_GLOBAL: &str = "__debug";

/// The longest text of a string a [`Variable`] shows.
const MAX_TEXT: usize = 2000;

/// What a debug build says of its functions (gen_debug.go's debugMeta).
#[derive(Deserialize, Debug)]
pub(crate) struct DebugMeta {
    pub slots: u32,
    pub funcs: Vec<DebugFunc>,
}

#[derive(Deserialize, Debug)]
pub(crate) struct DebugFunc {
    pub name: String,
    pub module: usize,
    /// The class of this; -1 for a function without one
    pub class: i64,
    pub vars: Vec<DebugVar>,
    pub stops: Vec<i32>,
}

/// A variable, which is there from the statements after `from` to those before `to`: lines and columns.
#[derive(Deserialize, Debug)]
pub(crate) struct DebugVar {
    pub name: String,
    #[serde(rename = "type")]
    pub typ: TypeMeta,
    pub from: (i32, i32),
    pub to: (i32, i32),
}

impl DebugFunc {
    /// The variables with their slots at a line and column, the nearest of each name.
    fn at(&self, place: (i32, i32)) -> Vec<(usize, &DebugVar)> {
        let mut out: Vec<(usize, &DebugVar)> = Vec::new();
        for (i, v) in self.vars.iter().enumerate() {
            if v.name.is_empty() || place <= v.from || place >= v.to {
                continue;
            }
            // A variable of an inner block hides the outer one of its name
            out.retain(|(_, o)| o.name != v.name);
            out.push((i, v));
        }
        out
    }
}

/// Decides, before every statement of the scripts loaded with it ([`super::load_script_debug`]), whether the
/// script goes on.
pub trait Debugger: Send + Sync {
    /// Whether to be told about statements. It is asked when a call into a script begins; while it is false,
    /// scripts run nearly as fast as ever.
    fn watching(&self) -> bool;

    /// A statement runs next. The script goes on when this returns; an error ends its call with that message.
    fn statement(&self, at: &mut Stand<'_, '_>) -> Result<(), String>;
}

/// A place in a script: a module and a 1-based line and column.
#[derive(Clone, Debug, PartialEq, Eq, Hash, Default)]
pub struct Place {
    pub module: String,
    pub line: i32,
    pub col: i32,
}

/// A call that is under way.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Frame {
    pub function: String,
    /// The class whose method it is.
    pub class: Option<String>,
    pub place: Place,
}

/// A call as its statements told of it.
#[derive(Default, Debug)]
pub(crate) struct Told {
    func: usize,
    pos: i32,
    depth: i32,
    /// The debug slots at its last statement; empty before its first
    raw: Vec<u8>,
}

/// What kind of thing a [`Variable`] holds.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Shape {
    Number,
    String,
    Bool,
    Null,
    Array,
    Map,
    /// An object of one of the script's classes.
    Object,
    /// One of the host's objects.
    Native,
    Promise,
}

/// A value while a script stands, for a person to read.
#[derive(Clone, Debug)]
pub struct Variable {
    pub name: String,
    /// Its type, as the script writes it.
    pub typ: String,
    pub shape: Shape,
    /// The value: a string quoted, an object as its class, an array as how many items it has.
    pub text: String,
    /// How many values are in it ([`Stand::parts`]).
    pub parts: usize,
    /// The value itself, when it is a number, string, bool or null, or one of the host's objects.
    pub value: Option<Value>,
    raw: u64,
    meta: TypeMeta,
}

impl Variable {
    /// The value as an expression takes it: a number, string or bool.
    fn plain(&self) -> Option<Value> {
        let simple = matches!(self.shape, Shape::Number | Shape::String | Shape::Bool);
        self.value.clone().filter(|_| simple)
    }
}

/// A script that stands before a statement.
pub struct Stand<'a, 'b> {
    caller: &'a mut Caller<'b, State>,
    /// The calls, the innermost last
    calls: Vec<Told>,
    entered: bool,
    script: Arc<ScriptInner>,
}

/// Runs the import `stop`: remembers the call and its variables, and asks the debugger.
pub(crate) fn stop(cx: &mut Caller<'_, State>, func: i32, pos: i32, depth: i32) -> wasmtime::Result<()> {
    let Some(dbg) = cx.data().debugger.clone() else {
        return Ok(());
    };
    let script = cx.data().script.clone();
    let Some(meta) = &script.debug else {
        return Ok(());
    };
    let Some(f) = usize::try_from(func).ok().and_then(|f| meta.funcs.get(f)) else {
        return Ok(());
    };
    let mut calls = std::mem::take(&mut cx.data_mut().calls);
    if pos < 0 {
        // A call begins: those as deep or deeper are over
        while calls.last().is_some_and(|c| c.depth >= depth) {
            calls.pop();
        }
        calls.push(Told {
            func: func as usize,
            pos: -1 - pos,
            depth,
            raw: Vec::new(),
        });
        cx.data_mut().calls = calls;
        return Ok(());
    }
    while calls.last().is_some_and(|c| c.depth > depth) {
        calls.pop();
    }
    let known = calls
        .last()
        .is_some_and(|c| c.depth == depth && c.func == func as usize);
    if !known {
        // The debugger began to watch in the middle of the call
        calls.push(Told {
            func: func as usize,
            depth,
            ..Told::default()
        });
    }
    let entered = calls.last().is_some_and(|c| c.raw.is_empty());
    if let Some(call) = calls.last_mut() {
        call.pos = pos;
        read_block(cx, meta.slots, 8 * (1 + f.vars.len()), &mut call.raw);
    }
    let mut stand = Stand {
        caller: cx,
        calls,
        entered,
        script,
    };
    let verdict = dbg.statement(&mut stand);
    let Stand {
        caller, calls, script, ..
    } = stand;
    caller.data_mut().calls = calls;
    verdict.map_err(|msg| wasmtime::Error::new(script.meta.error_at(pos, msg)))
}

impl Stand<'_, '_> {
    fn debug(&self) -> &DebugMeta {
        self.script.debug.as_ref().expect("a debug build")
    }

    /// Where the statement is that runs next.
    pub fn place(&self) -> Place {
        self.calls
            .last()
            .map(|c| place(&self.script.meta, c.pos))
            .unwrap_or_default()
    }

    /// The same without its names: the number of the module, the line and the column.
    pub fn spot(&self) -> (usize, i32, i32) {
        let (p, meta) = (self.calls.last().map_or(0, |c| c.pos), &self.script.meta);
        spot(meta, p)
    }

    /// How many calls are under way, from 1.
    pub fn depth(&self) -> i32 {
        self.calls.last().map_or(0, |c| c.depth)
    }

    /// Whether it is the first statement of its call.
    pub fn entered(&self) -> bool {
        self.entered
    }

    /// A number of the script's instance, its own among all.
    pub fn instance(&self) -> u64 {
        self.caller.data().id()
    }

    /// The entry module of the script.
    pub fn entry(&self) -> &str {
        &self.script.meta.entry
    }

    /// What the host gave the instance ([`Script::new_instance`]), when it is a T.
    pub fn data<T: std::any::Any>(&self) -> Option<&T> {
        self.caller.data().host_data().downcast_ref()
    }

    /// The indices of the calls to show: not the outside of an async function, whose inside is the next one.
    fn shown(&self) -> Vec<usize> {
        let calls = &self.calls;
        (0..calls.len())
            .rev()
            .filter(|&i| {
                let outside = calls[i].raw.is_empty() && calls.get(i + 1).is_some_and(|c| c.func == calls[i].func);
                !outside
            })
            .collect()
    }

    /// The calls that led here, the innermost first.
    pub fn calls(&self) -> Vec<Frame> {
        let meta = &self.script.meta;
        self.shown()
            .into_iter()
            .map(|i| {
                let c = &self.calls[i];
                let f = &self.debug().funcs[c.func];
                Frame {
                    function: f.name.clone(),
                    class: usize::try_from(f.class)
                        .ok()
                        .and_then(|k| meta.classes.get(k))
                        .map(|k| k.name.clone()),
                    place: place(meta, c.pos),
                }
            })
            .collect()
    }

    /// The variables of a call (0 is the innermost): its own in the order they are declared, then `this`.
    pub fn variables(&self, call: usize) -> Vec<Variable> {
        let Some(&i) = self.shown().get(call) else {
            return Vec::new();
        };
        let c = &self.calls[i];
        if c.raw.is_empty() {
            return Vec::new();
        }
        let f = &self.debug().funcs[c.func];
        let (_, line, col) = spot(&self.script.meta, c.pos);
        let mut out: Vec<Variable> = f
            .at((line, col))
            .into_iter()
            .map(|(i, v)| self.variable(&v.name, slot(&c.raw, 1 + i, &v.typ), &v.typ))
            .collect();
        if let Ok(class) = usize::try_from(f.class)
            && let Some(cm) = self.script.meta.classes.get(class)
        {
            let mut t = TypeMeta::object(&cm.name);
            t.c = class;
            out.push(self.variable("this", slot(&c.raw, 0, &t), &t));
        }
        out
    }

    /// What is in a variable: an object's fields, an array's items by number, a map's values by key, from the
    /// first'th on, at most `most`.
    pub fn parts(&self, v: &Variable, first: usize, most: usize) -> Vec<Variable> {
        let cx = &*self.caller;
        let p = v.raw as u32;
        if v.parts == 0 || p == 0 {
            return Vec::new();
        }
        let range = first.min(v.parts)..first.saturating_add(most).min(v.parts);
        match v.shape {
            Shape::Array => {
                let (st, e) = (u32_at(cx, p + 16), v.meta.elem());
                range
                    .map(|i| {
                        let raw = read_slot(cx, st + HEADER + 8 * i as u32, e);
                        self.variable(&i.to_string(), raw, e)
                    })
                    .collect()
            }
            Shape::Map => {
                let (ks, vs) = (u32_at(cx, p + 16), u32_at(cx, p + 20));
                let (kt, vt) = (v.meta.key(), v.meta.elem());
                range
                    .map(|i| {
                        let key = read_slot(cx, ks + HEADER + 8 * i as u32, kt);
                        let raw = read_slot(cx, vs + HEADER + 8 * i as u32, vt);
                        self.variable(&self.variable("", key, kt).text, raw, vt)
                    })
                    .collect()
            }
            Shape::Object => {
                let Some(cm) = self.class_of(p) else {
                    return Vec::new();
                };
                cm.fields[range]
                    .iter()
                    .map(|f| self.variable(&f.name, read_slot(cx, p + f.offset, &f.typ), &f.typ))
                    .collect()
            }
            _ => Vec::new(),
        }
    }

    /// The variable, or the part of one, that a path names in a call: `speed`, `this.pace`, `bag[0].name`,
    /// `names.length`. None when there is none, or one on the way is null.
    pub fn look(&self, call: usize, path: &str) -> Option<Variable> {
        let steps = path_steps(path)?;
        let (first, rest) = steps.split_first()?;
        let mut at = self.variables(call).into_iter().find(|v| v.name == *first)?;
        for step in rest {
            if matches!(step.as_str(), "length" | "size") && matches!(at.shape, Shape::Array | Shape::Map) {
                return Some(self.number(step, at.parts as f64));
            }
            if step == "length" && at.shape == Shape::String {
                let n = at
                    .value
                    .as_ref()
                    .and_then(Value::as_str)
                    .map_or(0, |s| s.chars().count());
                return Some(self.number(step, n as f64));
            }
            at = match at.shape {
                Shape::Array => self.parts(&at, step.parse().ok()?, 1).pop()?,
                Shape::Map => {
                    let wanted = quote(step);
                    let all = self.parts(&at, 0, usize::MAX);
                    all.into_iter().find(|v| v.name == *step || v.name == wanted)?
                }
                _ => self.parts(&at, 0, usize::MAX).into_iter().find(|v| v.name == *step)?,
            };
        }
        Some(at)
    }

    /// The value of an expression in a call.
    pub fn eval(&self, call: usize, watch: &Watch) -> Result<Value, String> {
        let mut missing = None;
        let mut values = Vec::with_capacity(watch.names.len());
        for (name, path) in &watch.names {
            match self.look(call, path) {
                None => missing = Some(format!("there is no {path} here")),
                Some(v) => match v.plain() {
                    Some(value) => values.push((name.as_str(), value)),
                    None => missing = Some(format!("{path} is {}, not a number, string or bool", v.text)),
                },
            }
        }
        if let Some(why) = missing {
            return Err(why);
        }
        let env = FnEnv(|name: &str| values.iter().find(|(n, _)| *n == name).map(|(_, v)| v.clone()));
        watch.program.eval(&env).map_err(|e| e.msg)
    }

    /// A message with the values of what it has in braces: `energy is {this.energy}`.
    pub fn message(&self, call: usize, m: &Message) -> String {
        let mut out = String::new();
        for piece in &m.pieces {
            match piece {
                Piece::Text(s) => out.push_str(s),
                Piece::Value(w) => match w.path().and_then(|p| self.look(call, p)) {
                    // One value alone may be anything
                    Some(v) => match v.plain() {
                        Some(s) => out.push_str(&s.to_string()),
                        None => out.push_str(&v.text),
                    },
                    None => match self.eval(call, w) {
                        Ok(v) => out.push_str(&v.to_string()),
                        Err(e) => out.push_str(&format!("({e})")),
                    },
                },
            }
        }
        out
    }

    fn number(&self, name: &str, v: f64) -> Variable {
        let mut t = TypeMeta::object("number");
        t.k = "n".into();
        self.variable(name, v.to_bits(), &t)
    }

    /// The class of the object at p.
    fn class_of(&self, p: u32) -> Option<&super::meta::ClassMeta> {
        let cls = i64::from(u32_at(&*self.caller, p) & 0x7fff_ffff) - TAG_CLASS;
        usize::try_from(cls).ok().and_then(|c| self.script.meta.classes.get(c))
    }

    fn variable(&self, name: &str, raw: u64, t: &TypeMeta) -> Variable {
        let cx = &*self.caller;
        let p = raw as u32;
        let mut value = None;
        let items = |n: u32, one: &str, more: &str| {
            let word = if n == 1 { one } else { more };
            (format!("{n} {word}"), n as usize)
        };
        let (shape, (text, parts)) = match t.k.as_str() {
            "n" => {
                let n = f64::from_bits(raw);
                value = Some(Value::num(n));
                (Shape::Number, (format_number(n), 0))
            }
            "b" => {
                value = Some(Value::bool(p != 0));
                (Shape::Bool, ((p != 0).to_string(), 0))
            }
            "s" => {
                let s = read_string(cx, p);
                let text = match s.char_indices().nth(MAX_TEXT) {
                    Some((end, _)) => format!("{}…", quote(&s[..end])),
                    None => quote(&s),
                };
                value = Some(Value::str(s));
                (Shape::String, (text, 0))
            }
            _ if p == 0 => {
                value = Some(Value::null());
                (Shape::Null, ("null".into(), 0))
            }
            "a" => (Shape::Array, items(u32_at(cx, p + 12), "item", "items")),
            "m" => (Shape::Map, items(u32_at(cx, p + 12), "entry", "entries")),
            "p" => {
                // gen_async.go's promise: its state first
                let text = match u32_at(cx, p + HEADER) {
                    0 => "waiting",
                    1 => "fulfilled",
                    _ => "failed",
                };
                (Shape::Promise, (text.into(), 0))
            }
            _ => match self.class_of(p) {
                Some(cm) if cm.native => {
                    let held = cx.data().nat_objs.get(&(u32_at(cx, p + HEADER) as i32));
                    value = held.cloned().map(|o| Value(Repr::Native(o)));
                    (Shape::Native, (cm.name.clone(), 0))
                }
                Some(cm) => (Shape::Object, (cm.name.clone(), cm.fields.len())),
                None => (Shape::Null, ("?".into(), 0)),
            },
        };
        Variable {
            name: name.into(),
            typ: t.name.clone(),
            shape,
            text,
            parts,
            value,
            raw,
            meta: t.clone(),
        }
    }
}

fn spot(meta: &ScriptMeta, pos: i32) -> (usize, i32, i32) {
    let i = usize::try_from(pos).unwrap_or(0) * 3;
    match meta.positions.get(i..i + 3) {
        Some(p) => (p[0] as usize, p[1], p[2]),
        None => (0, 1, 1),
    }
}

fn place(meta: &ScriptMeta, pos: i32) -> Place {
    let (m, line, col) = spot(meta, pos);
    Place {
        module: meta.modules.get(m).cloned().unwrap_or_default(),
        line,
        col,
    }
}

/// Slot i of the debug slots in raw.
fn slot(raw: &[u8], i: usize, t: &TypeMeta) -> u64 {
    let b: [u8; 8] = raw
        .get(8 * i..8 * i + 8)
        .and_then(|b| b.try_into().ok())
        .unwrap_or_default();
    let v = u64::from_le_bytes(b);
    // The high half is what another function left there
    if t.is("n") { v } else { v & 0xffff_ffff }
}

fn is_word(c: char) -> bool {
    c == '_' || c.is_ascii_alphanumeric()
}

/// The steps of a path: `bag[0].name` is bag, 0 and name.
fn path_steps(path: &str) -> Option<Vec<String>> {
    let mut out = Vec::new();
    let mut rest = path.trim();
    loop {
        let end = rest.find(|c| !is_word(c)).unwrap_or(rest.len());
        if end == 0 {
            return None;
        }
        out.push(rest[..end].to_string());
        rest = &rest[end..];
        while let Some(inside) = rest.strip_prefix('[') {
            let end = inside.find(']')?;
            let step = inside[..end].trim();
            out.push(step.trim_matches(['"', '\'']).to_string());
            rest = &inside[end + 1..];
        }
        if rest.is_empty() {
            return Some(out);
        }
        rest = rest.strip_prefix('.')?;
    }
}

/// An expression over what is in a script where it stands, such as `this.energy < 0.2 && t > 0`: Kiln's
/// expressions ([`expr`]), with the paths [`Stand::look`] takes as names.
#[derive(Clone, Debug)]
pub struct Watch {
    program: expr::Program,
    /// The names the program has for the paths
    names: Vec<(String, String)>,
    text: String,
}

impl Watch {
    /// Reads an expression.
    pub fn parse(text: &str) -> Result<Watch, String> {
        let lib = Library::std();
        // Paths become names of the same length or longer; errors are told without their column
        let (mut src, mut names) = (String::new(), Vec::<(String, String)>::new());
        let mut rest = text;
        while let Some(c) = rest.chars().next() {
            if c == '"' || c == '\'' {
                let mut end = rest.len();
                let mut escaped = false;
                for (i, d) in rest.char_indices().skip(1) {
                    if !escaped && d == c {
                        end = i + 1;
                        break;
                    }
                    escaped = !escaped && d == '\\';
                }
                src.push_str(&rest[..end]);
                rest = &rest[end..];
            } else if c.is_ascii_digit() {
                let end = rest.find(|c| !is_word(c) && c != '.').unwrap_or(rest.len());
                src.push_str(&rest[..end]);
                rest = &rest[end..];
            } else if is_word(c) {
                let end = path_end(rest);
                let path = &rest[..end];
                rest = &rest[end..];
                let called = rest.trim_start().starts_with('(');
                if matches!(path, "true" | "false" | "null") || called {
                    src.push_str(path);
                    continue;
                }
                let name = match names.iter().find(|(_, p)| p == path) {
                    Some((n, _)) => n.clone(),
                    None => {
                        let n = format!("v{}_", names.len());
                        names.push((n.clone(), path.to_string()));
                        n
                    }
                };
                src.push_str(&name);
            } else {
                src.push(c);
                rest = &rest[c.len_utf8()..];
            }
        }
        let scope = Scope::new(names.iter().map(|(n, _)| n));
        let program = expr::compile(&src, &lib, &scope, &Limits::default()).map_err(|e| {
            let mut msg = e.msg;
            for (n, p) in &names {
                msg = msg.replace(n, p);
            }
            msg
        })?;
        Ok(Watch {
            program,
            names,
            text: text.to_string(),
        })
    }

    pub fn text(&self) -> &str {
        &self.text
    }

    /// The path, when the expression is nothing else.
    fn path(&self) -> Option<&str> {
        match self.names.as_slice() {
            [(_, path)] if path == self.text.trim() => Some(path),
            _ => None,
        }
    }
}

/// Where the path that text starts with ends.
fn path_end(text: &str) -> usize {
    let mut end = text.find(|c| !is_word(c)).unwrap_or(text.len());
    loop {
        let rest = &text[end..];
        if let Some(inside) = rest.strip_prefix('[') {
            match inside.find(']') {
                Some(i) => end += i + 2,
                None => return end,
            }
        } else if let Some(next) = rest.strip_prefix('.') {
            match next.find(|c| !is_word(c)).unwrap_or(next.len()) {
                0 => return end,
                n => end += n + 1,
            }
        } else {
            return end;
        }
    }
}

#[derive(Clone, Debug)]
enum Piece {
    Text(String),
    Value(Watch),
}

/// A text with expressions in braces ([`Stand::message`]).
#[derive(Clone, Debug)]
pub struct Message {
    pieces: Vec<Piece>,
}

impl Message {
    pub fn parse(text: &str) -> Result<Message, String> {
        let mut pieces = Vec::new();
        let mut rest = text;
        while let Some(open) = rest.find('{') {
            let Some(len) = rest[open..].find('}') else {
                return Err("a { without its }".into());
            };
            if open > 0 {
                pieces.push(Piece::Text(rest[..open].into()));
            }
            pieces.push(Piece::Value(Watch::parse(rest[open + 1..open + len].trim())?));
            rest = &rest[open + len + 1..];
        }
        if !rest.is_empty() {
            pieces.push(Piece::Text(rest.into()));
        }
        Ok(Message { pieces })
    }

    fn watches(&self) -> impl Iterator<Item = &Watch> {
        self.pieces.iter().filter_map(|p| match p {
            Piece::Value(w) => Some(w),
            Piece::Text(_) => None,
        })
    }
}

/// The lines and names of a module that was compiled for debugging, read without loading it.
#[derive(Debug)]
pub struct DebugInfo {
    meta: ScriptMeta,
    debug: DebugMeta,
}

impl DebugInfo {
    /// Reads them. None for a module that wasn't compiled for debugging.
    pub fn read(module: &[u8]) -> Option<DebugInfo> {
        let meta = serde_json::from_slice(super::meta::custom_section(module, super::meta::META_SECTION)?).ok()?;
        let debug = read_debug(module).ok()??;
        Some(DebugInfo { meta, debug })
    }

    /// The modules whose scripts are in it.
    pub fn modules(&self) -> &[String] {
        &self.meta.modules
    }

    /// The functions of a module, with where the statements of each start.
    fn functions(&self, module: &str) -> impl Iterator<Item = (&DebugFunc, Vec<(i32, i32)>)> {
        let m = self.meta.modules.iter().position(|m| m == module);
        self.debug.funcs.iter().filter(move |f| Some(f.module) == m).map(|f| {
            let at = |&p: &i32| {
                let (_, line, col) = spot(&self.meta, p);
                (line, col)
            };
            (f, f.stops.iter().map(at).collect())
        })
    }

    /// The lines of a module where a statement starts, in order: where a script can stop.
    pub fn stop_lines(&self, module: &str) -> Vec<i32> {
        let mut lines: Vec<i32> = self
            .functions(module)
            .flat_map(|(_, stops)| stops.into_iter().map(|(line, _)| line))
            .collect();
        lines.sort_unstable();
        lines.dedup();
        lines
    }

    /// Whether an expression can have a value at a line of a module, by the names there; Err says why not.
    pub fn check_watch(&self, module: &str, line: i32, watch: &Watch) -> Result<(), String> {
        let found = self
            .functions(module)
            .find_map(|(f, stops)| Some((f, stops.into_iter().find(|p| p.0 == line)?)));
        let Some((f, at)) = found else {
            return Ok(());
        };
        watch
            .names
            .iter()
            .try_for_each(|(_, path)| self.check_path(f, at, path))
    }

    /// The same for a message.
    pub fn check_message(&self, module: &str, line: i32, message: &Message) -> Result<(), String> {
        message.watches().try_for_each(|w| self.check_watch(module, line, w))
    }

    fn check_path(&self, f: &DebugFunc, at: (i32, i32), path: &str) -> Result<(), String> {
        let meta = &self.meta;
        let steps = path_steps(path).ok_or_else(|| format!("{path} can't be read"))?;
        let class = usize::try_from(f.class).ok();
        let mut t = if steps[0] == "this" {
            let Some(cm) = class.and_then(|c| meta.classes.get(c)) else {
                return Err("there is no this in a function".into());
            };
            let mut t = TypeMeta::object(&cm.name);
            t.c = class.unwrap_or_default();
            t
        } else {
            let vars = f.at(at);
            match vars.iter().find(|(_, v)| v.name == steps[0]) {
                Some((_, v)) => v.typ.clone(),
                None => return Err(format!("there is no {} here", steps[0])),
            }
        };
        for step in &steps[1..] {
            t = match t.k.as_str() {
                "a" if step == "length" => return Ok(()),
                "m" if step == "size" => return Ok(()),
                "s" if step == "length" => return Ok(()),
                "a" if step.parse::<usize>().is_ok() => t.elem().clone(),
                "m" => t.elem().clone(),
                "c" => {
                    let Some(cm) = meta.classes.get(t.c).filter(|c| !c.native) else {
                        return Err(format!("what is in {} isn't known here", t.name));
                    };
                    match cm.fields.iter().find(|f| f.name == *step) {
                        Some(f) => f.typ.clone(),
                        None => return Err(format!("{} has no field {step}", cm.name)),
                    }
                }
                // What an interface holds shows only while it runs
                "i" | "g" => return Ok(()),
                _ => return Err(format!("{} has no {step}", t.name)),
            };
        }
        Ok(())
    }
}

/// Reads a debug build's section.
pub(crate) fn read_debug(module: &[u8]) -> Result<Option<DebugMeta>, Error> {
    let Some(raw) = super::meta::custom_section(module, DEBUG_SECTION) else {
        return Ok(None);
    };
    serde_json::from_slice(raw)
        .map(Some)
        .map_err(|e| Error::host(format!("a compiled script with broken names for debugging: {e}")))
}
