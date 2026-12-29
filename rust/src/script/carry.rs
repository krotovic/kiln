//! Taking over the values another instance's object has: how a host swaps a script for a newer version of it while
//! it runs. Values are copied from memory to memory, so whatever fields share or point back at stays shared.

use std::collections::{HashMap, HashSet, VecDeque};

use wasmtime::{AsContext, Store};

use super::instance::{
    Instance, State, call_export, handle_get, helper, read_slot, read_string, rt, u32_at, write_slot,
};
use super::meta::{
    ClassMeta, HEADER, MAP_REF_VALS, MAP_STR_KEYS, SCRATCH, TAG_ARR_REFS, TAG_ARR_VALS, TAG_CLASS, TypeMeta,
};
use super::{Error, ScriptMeta};
use crate::value::{Repr, Value};

/// A value that has been made but not filled in yet.
enum Fill {
    /// Elements of the old array to the new one
    Array(u32, u32, TypeMeta),
    Map(u32, u32, TypeMeta),
    /// An object's fields, by the old and the new class
    Object(u32, u32, usize, usize),
}

struct Carry<'a> {
    old: &'a mut Store<State>,
    new: &'a mut Store<State>,
    /// The new address of what was copied, by its old one
    made: HashMap<u32, u32>,
    /// What the field being copied added to made
    fresh: Vec<u32>,
    todo: VecDeque<Fill>,
}

fn class_at(cx: &Store<State>, p: u32) -> Option<usize> {
    usize::try_from(i64::from(u32_at(cx, p) & 0x7fff_ffff) - TAG_CLASS).ok()
}

/// Whether objects of both classes have the same fields.
fn alike(a: &ClassMeta, b: &ClassMeta) -> bool {
    a.fields.len() == b.fields.len()
        && a.fields
            .iter()
            .all(|f| b.fields.iter().any(|g| g.name == f.name && g.canon == f.canon))
}

impl Carry<'_> {
    /// The new instance's copy of the old one's value, or None when it can't have one. What it refers to is made,
    /// and filled in later.
    fn value(&mut self, raw: u64, t: &TypeMeta) -> Result<Option<u64>, Error> {
        if !t.is_ref() {
            return Ok(Some(raw));
        }
        let p = raw as u32;
        if t.is("s") {
            let s = read_string(self.old, p);
            return super::instance::new_string(self.new, &s).map(|p| Some(u64::from(p)));
        }
        if p == 0 {
            return Ok(Some(0));
        }
        if let Some(&q) = self.made.get(&p) {
            return Ok(Some(u64::from(q)));
        }
        let r = rt(self.new);
        let q = match t.k.as_str() {
            "a" => {
                let tag = if t.elem().is_ref() { TAG_ARR_REFS } else { TAG_ARR_VALS };
                let n = u32_at(self.old, p + 12);
                let q = helper(self.new, &r.arr_new, (tag, n as i32))? as u32;
                self.todo.push_back(Fill::Array(p, q, t.clone()));
                q
            }
            "m" => {
                let mut flags = if t.key().is("s") { MAP_STR_KEYS } else { 0 };
                if t.elem().is_ref() {
                    flags |= MAP_REF_VALS;
                }
                let q = helper(self.new, &r.map_new, flags)? as u32;
                self.todo.push_back(Fill::Map(p, q, t.clone()));
                q
            }
            // what waited for a promise is code of the old script
            "p" => return Ok(None),
            _ => return self.object(p),
        };
        self.made.insert(p, q);
        self.fresh.push(p);
        Ok(Some(u64::from(q)))
    }

    fn object(&mut self, p: u32) -> Result<Option<u64>, Error> {
        let (was, is) = (self.old.data().script.clone(), self.new.data().script.clone());
        let Some((from, a)) = class_at(self.old, p).and_then(|c| Some((c, was.meta.classes.get(c)?))) else {
            return Ok(None);
        };
        if a.native {
            let nh = u32_at(self.old, p + HEADER) as i32;
            let Some(obj) = self.old.data().nat_objs.get(&nh).cloned() else {
                return Ok(None);
            };
            // one that the new script never names is of no use to it
            let known = is
                .native_classes
                .contains_key(&format!("{}:{}", obj.host(), obj.class()));
            return match known {
                true => {
                    let t = TypeMeta::object(&a.name);
                    super::instance::to_wasm(self.new, &Value(Repr::Native(obj)), &t).map(Some)
                }
                false => Ok(None),
            };
        }
        let canon = a.canon();
        let Some(to) = is.meta.classes.iter().position(|b| !b.native && b.canon() == canon) else {
            return Ok(None);
        };
        // the constructor doesn't run again, so nothing could give a field that is new its value
        if !alike(a, &is.meta.classes[to]) {
            return Ok(None);
        }
        let q = call_export(self.new, &format!("n{to}"), &[])? as u32;
        self.made.insert(p, q);
        self.fresh.push(p);
        self.todo.push_back(Fill::Object(p, q, from, to));
        Ok(Some(u64::from(q)))
    }

    /// Fills in everything that was made. False when some of it can't be.
    fn fill(&mut self) -> Result<bool, Error> {
        while let Some(next) = self.todo.pop_front() {
            match next {
                Fill::Array(p, q, t) => {
                    let e = t.elem();
                    let (n, from, to) = (
                        u32_at(self.old, p + 12),
                        u32_at(self.old, p + 16),
                        u32_at(self.new, q + 16),
                    );
                    for i in 0..n {
                        let raw = read_slot(self.old, from + HEADER + 8 * i, e);
                        let Some(v) = self.value(raw, e)? else {
                            return Ok(false);
                        };
                        write_slot(self.new, to + HEADER + 8 * i, v, e);
                    }
                }
                Fill::Map(p, q, t) => {
                    let (kt, vt) = (t.key(), t.elem());
                    let (n, ks, vs) = (
                        u32_at(self.old, p + 12),
                        u32_at(self.old, p + 16),
                        u32_at(self.old, p + 20),
                    );
                    let put = rt(self.new).map_put;
                    for i in 0..n {
                        let k = read_slot(self.old, ks + HEADER + 8 * i, kt);
                        let v = read_slot(self.old, vs + HEADER + 8 * i, vt);
                        let (Some(k), Some(v)) = (self.value(k, kt)?, self.value(v, vt)?) else {
                            return Ok(false);
                        };
                        write_slot(self.new, SCRATCH, k, kt);
                        write_slot(self.new, SCRATCH + 8, v, vt);
                        helper(self.new, &put, q as i32)?;
                    }
                }
                Fill::Object(p, q, from, to) => {
                    let (was, is) = (self.old.data().script.clone(), self.new.data().script.clone());
                    for f in &was.meta.classes[from].fields {
                        let g = is.meta.classes[to]
                            .fields
                            .iter()
                            .find(|g| g.name == f.name)
                            .expect("alike");
                        let raw = read_slot(self.old, p + f.offset, &f.typ);
                        let Some(v) = self.value(raw, &f.typ)? else {
                            return Ok(false);
                        };
                        write_slot(self.new, q + g.offset, v, &g.typ);
                    }
                }
            }
        }
        Ok(true)
    }
}

/// Whether two instances of one script have the same value: the same numbers, strings and host objects, in the same
/// structure.
fn same(a: &Store<State>, x: u64, b: &Store<State>, y: u64, t: &TypeMeta) -> bool {
    let meta: &ScriptMeta = &a.as_context().data().script.meta;
    let mut seen: HashSet<(u32, u32)> = HashSet::new();
    let mut todo: Vec<(u64, u64, &TypeMeta)> = vec![(x, y, t)];
    while let Some((x, y, t)) = todo.pop() {
        if !t.is_ref() {
            if x != y {
                return false;
            }
            continue;
        }
        let (p, q) = (x as u32, y as u32);
        if t.is("s") {
            if read_string(a, p) != read_string(b, q) {
                return false;
            }
            continue;
        }
        if p == 0 || q == 0 {
            if p != q {
                return false;
            }
            continue;
        }
        if !seen.insert((p, q)) {
            continue;
        }
        match t.k.as_str() {
            "a" | "m" => {
                let n = u32_at(a, p + 12);
                if n != u32_at(b, q + 12) {
                    return false;
                }
                let mut stores = vec![(16, t.elem())];
                if t.is("m") {
                    stores = vec![(16, t.key()), (20, t.elem())];
                }
                for (at, e) in stores {
                    let (s, r) = (u32_at(a, p + at), u32_at(b, q + at));
                    todo.extend((0..n).map(|i| {
                        let i = HEADER + 8 * i;
                        (read_slot(a, s + i, e), read_slot(b, r + i, e), e)
                    }));
                }
            }
            "p" => return false,
            _ => {
                let (Some(c), Some(d)) = (class_at(a, p), class_at(b, q)) else {
                    return false;
                };
                let Some(cm) = meta.classes.get(c).filter(|_| c == d) else {
                    return false;
                };
                if cm.native {
                    let object = |cx: &Store<State>, p: u32| {
                        let nh = u32_at(cx, p + HEADER) as i32;
                        cx.data().nat_objs.get(&nh).map(|o| o.id())
                    };
                    if object(a, p) != object(b, q) {
                        return false;
                    }
                }
                for f in cm.fields.iter().filter(|_| !cm.native) {
                    todo.push((
                        read_slot(a, p + f.offset, &f.typ),
                        read_slot(b, q + f.offset, &f.typ),
                        &f.typ,
                    ));
                }
            }
        }
    }
    true
}

impl Instance {
    /// Takes over the values of old's fields, private and readonly ones too: those the class of self has by the
    /// same name and type. For swapping a script for a newer version of it while it runs. Returns the names of the
    /// fields it took.
    ///
    /// Objects, arrays and maps are copied with everything they hold, and what fields share stays shared. A field
    /// isn't taken when that holds a promise, or an object of a class that is gone or has other fields now.
    ///
    /// `made` is another instance of old's script that nothing was called on yet. A field that has the same value
    /// there was never changed, so it isn't taken and starts with what the new script gives it.
    ///
    /// Nothing the old script was waiting for goes on. After an error (the values need more memory than a call may
    /// take) self has only some of the values, so make another instance.
    pub fn take_over(&mut self, old: &mut Instance, made: Option<&mut Instance>) -> Result<Vec<String>, Error> {
        let (was, is) = (old.script.0.clone(), self.script.0.clone());
        let (Some(from), Some(to)) = (old.store.data().class, self.store.data().class) else {
            return Err(Error::host("an instance without an object has no fields"));
        };
        let this = |i: &mut Instance| {
            let h = i.store.data().this;
            handle_get(&mut i.store, h)
        };
        let p = this(old)?;
        let made = match made {
            Some(m) if std::sync::Arc::ptr_eq(&m.script.0, &was) && m.store.data().class == Some(from) => {
                let q = this(m)?;
                Some((&m.store, q))
            }
            Some(_) => return Err(Error::host("an instance of another script")),
            None => None,
        };
        self.begin();
        let q = this(self)?;
        let mut names = Vec::new();
        let mut carry = Carry {
            old: &mut old.store,
            new: &mut self.store,
            made: HashMap::from([(p, q)]),
            fresh: Vec::new(),
            todo: VecDeque::new(),
        };
        for f in &was.meta.classes[from].fields {
            let mut fields = is.meta.classes[to].fields.iter();
            let Some(g) = fields.find(|g| g.name == f.name && g.canon == f.canon) else {
                continue;
            };
            let raw = read_slot(carry.old, p + f.offset, &f.typ);
            if let Some((cx, m)) = &made
                && same(carry.old, raw, cx, read_slot(*cx, m + f.offset, &f.typ), &f.typ)
            {
                continue;
            }
            carry.fresh.clear();
            carry.todo.clear();
            match carry.value(raw, &f.typ)? {
                Some(v) if carry.fill()? => {
                    write_slot(carry.new, q + g.offset, v, &g.typ);
                    names.push(f.name.clone());
                }
                _ => {
                    for p in std::mem::take(&mut carry.fresh) {
                        carry.made.remove(&p);
                    }
                }
            }
        }
        self.end()?;
        Ok(names)
    }
}
