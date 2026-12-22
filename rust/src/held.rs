//! What a host holds of a running script: its objects and the promises natives made.

use std::sync::Arc;
use std::sync::atomic::{AtomicI32, Ordering};

use crate::script::TypeMeta;

/// An object of a script the host holds, by its handle in its instance.
#[derive(Clone)]
pub(crate) struct ScriptObject(pub(crate) Arc<ScriptRef>);

pub(crate) struct ScriptRef {
    pub(crate) instance: u64,
    pub(crate) handle: AtomicI32,
    pub(crate) class: usize,
    pub(crate) class_name: Arc<str>,
}

impl ScriptObject {
    pub(crate) fn handle(&self) -> i32 {
        self.0.handle.load(Ordering::Relaxed)
    }
}

/// A promise a native made, as the script gets it.
#[derive(Clone)]
pub(crate) struct ScriptPromise(pub(crate) Resolver);

/// Settles a promise a native made ([`crate::Call::new_promise`]). Resolving and rejecting run, under fresh
/// budgets, what waited for it, so they are calls into the instance: they come between its other calls, never from
/// inside a native. A promise settles once; settling it again does nothing.
#[derive(Clone)]
pub struct Resolver(pub(crate) Arc<ResolverInner>);

pub(crate) struct ResolverInner {
    pub(crate) instance: u64,
    /// 0 once it settled
    pub(crate) handle: AtomicI32,
    pub(crate) value: TypeMeta,
    pub(crate) err: Option<TypeMeta>,
}

impl Resolver {
    pub(crate) fn handle(&self) -> i32 {
        self.0.handle.load(Ordering::Relaxed)
    }

    /// Whether the promise hasn't settled.
    pub fn pending(&self) -> bool {
        self.handle() != 0
    }
}
