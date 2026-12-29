//! Kiln's Rust runtime. Kiln is a statically typed subset of TypeScript for embedding: its Go compiler
//! (`github.com/krotovic/kiln/language`) turns scripts into WebAssembly modules, which this crate runs on wasmtime
//! the way the Go host (wazero) and the browser's (`@krotovic/kiln`) do, through the same interface
//! (`language/abi.go`); and it evaluates Kiln's expressions with its own interpreter, as Go does.
//!
//! - [`load_script`] loads a compiled module against the [`HostModule`]s it was compiled with; [`Script`] makes
//!   [`Instance`]s of its classes and calls their methods with [`Value`]s.
//! - [`expr`] compiles and evaluates expressions.
//!
//! Running scripts is the feature `runtime`, on by default. Without it only [`expr`] and [`Value`] are here, which build
//! for the browser too.

// The values of scripts are here without the scripts that use them.
#![cfg_attr(not(feature = "runtime"), allow(dead_code))]

pub mod expr;
pub mod gofmt;
#[cfg(feature = "runtime")]
mod held;
#[cfg(feature = "runtime")]
mod script;
mod value;

#[cfg(feature = "runtime")]
pub use held::Resolver;
#[cfg(feature = "runtime")]
pub use script::{
    Call, Class, DebugInfo, Debugger, Error, Frame, HostModule, Instance, Interface, InterfaceMember,
    MAX_PENDING_PROMISES, Message, NativeError, NativeResult, Place, Script, ScriptError, Shape, Stand, Variable,
    Watch, load_script, load_script_debug,
};
pub use value::{Kind, MapValue, NativeObject, Record, Value};
