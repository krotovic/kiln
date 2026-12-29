//! Kiln's Rust runtime against the Go compiler's modules: every shared case of language/testdata/scripts that
//! runs, the instances, natives and collector checks the browser's runtime makes (js/src/script.test.ts), the
//! satisfies check against Go's, and numbers and strings as Go writes, reads and quotes them. The fixtures are
//! written by Go's TestWriteRuntimeFixtures, which these tests run first, so they need Go.

use std::collections::{HashMap, VecDeque};
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex, OnceLock};
use std::time::Instant;

use kiln::gofmt::{format_number, parse_number, quote};
use kiln::{
    Call, DebugInfo, Debugger, Error, HostModule, Instance, Interface, Message, NativeResult, Resolver, Shape, Stand,
    Value, Watch, load_script, load_script_debug,
};

#[derive(serde::Deserialize)]
struct Fixtures {
    cases: Vec<FixtureCase>,
    modules: HashMap<String, String>,
    hosts: HashMap<String, String>,
    formats: Vec<FormatCase>,
    parses: Vec<ParseCase>,
    quotes: HashMap<String, String>,
    interfaces: HashMap<String, serde_json::Value>,
    satisfies: Vec<SatisfiesCase>,
}

#[derive(serde::Deserialize)]
struct FixtureCase {
    name: String,
    module: String,
    debug: String,
    want: Option<String>,
    logs: Option<String>,
    eval: Option<String>,
}

#[derive(serde::Deserialize)]
struct FormatCase {
    bits: String,
    text: String,
}

#[derive(serde::Deserialize)]
struct ParseCase {
    text: String,
    bits: Option<String>,
}

#[derive(serde::Deserialize)]
struct SatisfiesCase {
    module: String,
    host: String,
    interface: String,
    why: String,
}

fn dir() -> PathBuf {
    Path::new(env!("CARGO_TARGET_TMPDIR")).join("kiln-fixtures")
}

/// Has Go write the fixtures, once for the tests of this file.
fn fixtures() -> &'static Fixtures {
    static FIXTURES: OnceLock<Fixtures> = OnceLock::new();
    FIXTURES.get_or_init(|| {
        let root = Path::new(env!("CARGO_MANIFEST_DIR")).join("..");
        let out = Command::new("go")
            .args(["test", "./language", "-run", "^TestWriteRuntimeFixtures$", "-count=1"])
            .current_dir(&root)
            .env("KILN_FIXTURES", dir())
            .output()
            .expect("the runtime's tests need Go (https://go.dev/dl) to compile their scripts");
        assert!(
            out.status.success(),
            "writing the fixtures failed:\n{}",
            String::from_utf8_lossy(&out.stdout)
        );
        let raw = std::fs::read_to_string(dir().join("fixtures.json")).expect("fixtures.json");
        serde_json::from_str(&raw).expect("the fixtures' JSON")
    })
}

fn module(file: &str) -> Vec<u8> {
    std::fs::read(dir().join(file)).expect("a fixture module")
}

fn float(bits: &str) -> f64 {
    f64::from_bits(u64::from_str_radix(bits, 16).expect("hex bits"))
}

type Settle = Box<dyn FnOnce(&mut Instance) -> Result<(), Error> + Send>;

/// What a case's natives get, as script_test.go's caseData: what it logs, and the promises to settle in order.
#[derive(Default)]
struct CaseData {
    logs: Vec<String>,
    pending: VecDeque<Settle>,
    resolvers: Vec<Resolver>,
}

/// A native's promise that the harness settles with settle once main returned.
fn later(
    call: &mut Call<'_, '_>,
    settle: impl FnOnce(&Resolver, &mut Instance) -> Result<(), Error> + Send + 'static,
) -> NativeResult {
    let (p, r) = call.new_promise()?;
    let data = call.data_mut::<CaseData>().ok_or("no harness settles promises here")?;
    data.resolvers.push(r.clone());
    data.pending.push_back(Box::new(move |inst| settle(&r, inst)));
    Ok(p)
}

/// The cases' "test" host module, as script_test.go has it.
fn test_host() -> HostModule {
    let objects = HostModule::new("test", "");
    let probes = objects.clone();
    let (remotes, errors) = (objects.clone(), objects.clone());
    HostModule::new("test", fixtures().hosts["test"].as_str())
        .native("log", |call, _, args| {
            let line = args[0].as_str().unwrap_or_default().to_string();
            if let Some(d) = call.data_mut::<CaseData>() {
                d.logs.push(line);
            } else if let Some(logs) = call.data_mut::<Vec<String>>() {
                logs.push(line);
            }
            Ok(Value::default())
        })
        .native("later", |call, _, args| {
            let v = args[0].clone();
            later(call, move |r, inst| r.resolve(inst, v))
        })
        .native("describe", |_, _, args| {
            let entries: Vec<String> = args[0]
                .as_map()
                .map(|m| m.iter().map(|(k, v)| format!("{k}={v}")).collect())
                .unwrap_or_default();
            Ok(Value::str(format!("{}|{}", entries.join(";"), args[1])))
        })
        .native("relay", |_, _, args| Ok(args[0].clone()))
        .native("told", |_, _, args| {
            let r = args[0].as_record().ok_or("not a signal")?;
            let mut out = r.name().to_string();
            for (name, v) in &r.fields {
                out += &format!(" {name}={v}");
            }
            Ok(Value::str(out))
        })
        .native("laterText", |call, _, args| {
            let v = args[0].clone();
            later(call, move |r, inst| r.resolve(inst, v))
        })
        .native("failLater", move |call, _, args| {
            let e = objects.object("ProbeError", args[0].as_str().unwrap_or_default().to_string());
            later(call, move |r, inst| r.reject(inst, e))
        })
        .native("ProbeError.code", |_, this, _| {
            Ok(Value::str(this.payload::<String>().ok_or("not a ProbeError")?.as_str()))
        })
        .native("remote", move |_, _, args| {
            Ok(remotes.object("Remote", args[0].as_str().unwrap_or_default().to_string()))
        })
        .native("Remote.name", |_, this, _| {
            Ok(Value::str(this.payload::<String>().ok_or("not a Remote")?.as_str()))
        })
        .native("Remote.call", move |call, this, args| {
            let failure = errors.object("ProbeError", this.payload::<String>().ok_or("not a Remote")?.clone());
            let args = args.to_vec();
            later(call, move |r, inst| match args[0].as_str().unwrap_or_default() {
                "sum" => {
                    let n = args[1..].iter().filter_map(Value::as_number).sum::<f64>();
                    r.resolve(inst, Value::num(n))
                }
                "list" => r.resolve(inst, Value::array(args[1..].to_vec())),
                "fail" => r.reject(inst, failure),
                _ => {
                    let parts: Vec<String> = args.iter().map(ToString::to_string).collect();
                    r.resolve(inst, Value::str(parts.join(" ")))
                }
            })
        })
        .native("probe", move |_, _, args| {
            Ok(probes.object("Probe", args[0].as_str().unwrap_or_default().to_string()))
        })
        .native("Probe.name", |_, this, _| {
            Ok(Value::str(this.payload::<String>().ok_or("not a Probe")?.as_str()))
        })
        .native("Probe.twice", |_, _, args| {
            let n = args[0].as_number().unwrap_or_default();
            if n < 0.0 {
                return Err("no negative numbers".into());
            }
            Ok(Value::num(n * 2.0))
        })
}

/// A value written as the cases' want sections write it (show in script_test.go).
fn show(v: &Value) -> String {
    use kiln::Kind;
    match v.kind() {
        Kind::String => quote(v.as_str().unwrap()),
        Kind::Number => format_number(v.as_number().unwrap()),
        Kind::Array => format!(
            "[{}]",
            v.as_array().unwrap().iter().map(show).collect::<Vec<_>>().join(", ")
        ),
        Kind::Map => format!(
            "{{{}}}",
            v.as_map()
                .unwrap()
                .iter()
                .map(|(k, x)| format!("{}: {}", show(k), show(x)))
                .collect::<Vec<_>>()
                .join(", ")
        ),
        Kind::Object => v.class_name().unwrap_or("?").to_string(),
        Kind::Nothing => "nothing".into(),
        _ => v.to_string(),
    }
}

/// Calls the case's main, then settles the promises its natives made, in order, as they are made.
fn run_main(module: &[u8], host: &HostModule) -> (Value, Vec<String>, Result<(), Error>) {
    run_script(&load_script(module, &[host]).expect("the case loads"))
}

fn run_script(script: &kiln::Script) -> (Value, Vec<String>, Result<(), Error>) {
    let mut inst = script.instantiate(CaseData::default()).expect("an instance");
    let mut got = inst.call_function("main", &[]);
    while got.is_ok() {
        let Some(next) = inst.data_mut::<CaseData>().unwrap().pending.pop_front() else {
            break;
        };
        if let Err(e) = next(&mut inst) {
            got = Err(e);
        }
    }
    let logs = std::mem::take(&mut inst.data_mut::<CaseData>().unwrap().logs);
    match got {
        Ok(v) => (v, logs, Ok(())),
        Err(e) => (Value::default(), logs, Err(e)),
    }
}

#[test]
fn shared_script_cases() {
    let fx = fixtures();
    let host = test_host();
    let mut failures = Vec::new();
    let watcher = Arc::new(LooksAtAll::default());
    // Each runs as it is, and compiled for debugging with everything looked at before every statement
    let runs = fx.cases.iter().flat_map(|c| [(c, false), (c, true)]);
    for (c, debug) in runs {
        let (got, logs, err) = if debug {
            run_script(&load_script_debug(&module(&c.debug), &[&host], watcher.clone()).expect("the case loads"))
        } else {
            run_main(&module(&c.module), &host)
        };
        match (&c.eval, &err) {
            (Some(want), Err(Error::Script(e))) if e.to_string().contains(want.as_str()) => {}
            (Some(want), _) => failures.push(format!(
                "{}: main() = {}, {err:?}; want an evaluation error with {want:?}",
                c.name,
                show(&got)
            )),
            (None, Err(e)) => failures.push(format!("{}: main(): {e}", c.name)),
            (None, Ok(())) => {}
        }
        if let Some(want) = &c.want
            && &show(&got) != want
        {
            failures.push(format!("{}: main() = {}, want {want}", c.name, show(&got)));
        }
        if let Some(want) = &c.logs
            && &logs.join("\n") != want
        {
            failures.push(format!("{}: logs:\n{}\nwant:\n{want}", c.name, logs.join("\n")));
        }
    }
    assert!(
        failures.is_empty(),
        "{} of {} cases failed:\n{}",
        failures.len(),
        fx.cases.len(),
        failures.join("\n\n")
    );
    assert!(fx.cases.len() > 50, "only {} cases", fx.cases.len());
    assert!(watcher.0.load(Ordering::Relaxed) > 1000);
}

#[test]
fn numbers_are_written_as_go_writes_them() {
    for f in &fixtures().formats {
        assert_eq!(format_number(float(&f.bits)), f.text, "bits {}", f.bits);
    }
}

#[test]
fn numbers_are_read_as_go_reads_them() {
    for p in &fixtures().parses {
        let v = parse_number(&p.text).filter(|f| f.is_finite());
        match &p.bits {
            None => assert!(v.is_none(), "{:?} read as {v:?}, but Go refuses it", p.text),
            Some(bits) => {
                let v = v.unwrap_or_else(|| panic!("{:?} wasn't read", p.text));
                assert_eq!(
                    v.to_bits(),
                    float(bits).to_bits(),
                    "{:?} = {v}, want {}",
                    p.text,
                    float(bits)
                );
            }
        }
    }
}

#[test]
fn strings_are_quoted_as_go_quotes_them() {
    for (s, q) in &fixtures().quotes {
        assert_eq!(&quote(s), q);
    }
}

fn behaviour_host() -> HostModule {
    HostModule::new("host", fixtures().hosts["host"].as_str()).native("log", |call, _, args| {
        call.data_mut::<Vec<String>>()
            .unwrap()
            .push(args[0].as_str().unwrap().to_string());
        Ok(Value::default())
    })
}

#[test]
fn an_instance_takes_props_keeps_its_fields_and_calls_its_host() {
    let host = behaviour_host();
    let script = load_script(&module(&fixtures().modules["door"]), &[&host]).unwrap();
    let class = script.default_class().unwrap();
    assert_eq!(class.name(), "Door");
    let interfaces = Interface::parse_all(&fixtures().interfaces["host"].to_string()).unwrap();
    assert_eq!(class.satisfies(&interfaces["Behaviour"]), Ok(()));
    let mut door = script.new_instance(&class, Vec::<String>::new()).unwrap();
    assert_eq!(door.field_kind("speed"), Some(kiln::Kind::Number));
    assert_eq!(door.field_kind("opened"), None);
    assert!(door.set("speed", Value::str("fast")).is_err());
    door.set("speed", Value::num(2.0)).unwrap();
    assert!(door.has_method("onUpdate") && !door.has_method("onStart"));
    door.call("onUpdate", &[Value::num(0.5)]).unwrap();
    door.call("onUpdate", &[Value::num(0.5)]).unwrap();
    assert_eq!(door.data::<Vec<String>>().unwrap(), &["hi 1", "hi 2"]);
    assert_eq!(door.get("greeting"), Some(Value::str("hi")));
    let err = door.call("onUpdate", &[Value::str("x")]).unwrap_err();
    assert_eq!(err.to_string(), "Door.onUpdate wants a number, not a string");
}

#[test]
fn a_native_knows_where_it_is_called() {
    let host = HostModule::new("host", fixtures().hosts["host"].as_str()).native("log", |call, _, _| {
        let place = call.place();
        *call.data_mut().unwrap() = place;
        Ok(Value::default())
    });
    let script = load_script(&module(&fixtures().modules["door"]), &[&host]).unwrap();
    let nowhere = (String::new(), 0, 0);
    let mut door = script.new_instance(&script.default_class().unwrap(), nowhere).unwrap();
    door.call("onUpdate", &[Value::num(0.5)]).unwrap();
    assert_eq!(
        door.data::<(String, i32, i32)>().unwrap(),
        &("script/main".to_string(), 9, 5)
    );
}

#[test]
fn a_script_compiled_against_another_host_module_is_refused() {
    let fx = fixtures();
    let changed = HostModule::new(
        "test",
        format!("{}\nexport interface Extra {{ x: number }}", fx.hosts["test"]),
    );
    let logging = fx.cases.iter().find(|c| c.logs.is_some()).unwrap();
    let err = load_script(&module(&logging.module), &[&changed]).unwrap_err();
    assert!(err.to_string().contains("another version"), "{err}");
    let err = load_script(&module(&fx.modules["door"]), &[]).unwrap_err();
    assert!(err.to_string().contains("doesn't offer"), "{err}");
    let host = HostModule::new("host", fx.hosts["host"].as_str());
    let err = load_script(&module(&fx.modules["door"]), &[&host]).unwrap_err();
    assert_eq!(err.to_string(), "the host gives no code for the native log of \"host\"");
    assert!(
        load_script(b"not a module", &[])
            .unwrap_err()
            .to_string()
            .contains("not a compiled script")
    );
}

#[test]
fn the_collector_frees_garbage_and_keeps_what_the_instance_and_the_host_hold() {
    let script = load_script(&module(&fixtures().modules["churn"]), &[]).unwrap();
    let mut churn = script.new_instance(&script.default_class().unwrap(), ()).unwrap();
    for i in 0..200 {
        churn.call("churn", &[Value::num(f64::from(i))]).unwrap();
    }
    assert_eq!(churn.call("label", &[]).unwrap(), Value::str("kept 199"));
    let item = churn.call("make", &[Value::str("apple")]).unwrap();
    churn.keep(std::slice::from_ref(&item));
    for i in 0..50 {
        churn.call("churn", &[Value::num(f64::from(i))]).unwrap();
    }
    assert_eq!(
        churn.call_on(&item, "describe", &[]).unwrap(),
        Value::str("apple:new,APPLE")
    );
    let other = churn.call("make", &[Value::str("pear")]).unwrap();
    churn.call("label", &[]).unwrap();
    let err = churn.call_on(&other, "describe", &[]).unwrap_err();
    assert!(err.to_string().contains("isn't an object of this script"), "{err}");
    // more than the heap budget kept is refused
    let err = churn.call("hoard", &[Value::num(3000.0)]).unwrap_err();
    assert!(err.to_string().contains("memory"), "{err}");
}

#[derive(Debug)]
struct Tag {
    name: String,
}

#[test]
fn natives_take_and_give_objects_arrays_and_maps_and_dropped_host_objects_are_released() {
    let maker = HostModule::new("objects", "");
    let tags = maker.clone();
    let objects = HostModule::new("objects", fixtures().hosts["objects"].as_str())
        .native("tag", move |_, _, args| {
            Ok(tags.object(
                "Tag",
                Tag {
                    name: args[0].as_str().unwrap().into(),
                },
            ))
        })
        .native("Tag.name", |_, this, _| {
            Ok(Value::str(this.payload::<Tag>().unwrap().name.as_str()))
        })
        .native("Tag.shout", |_, this, _| {
            Ok(Value::str(this.payload::<Tag>().unwrap().name.to_uppercase() + "!"))
        })
        .native("sum", |_, _, args| {
            Ok(Value::num(
                args[0]
                    .as_array()
                    .unwrap_or_default()
                    .iter()
                    .filter_map(Value::as_number)
                    .sum(),
            ))
        })
        .native("counts", |_, _, args| {
            let mut counts: Vec<(Value, f64)> = Vec::new();
            for w in args[0].as_array().unwrap() {
                match counts.iter_mut().find(|(k, _)| k == w) {
                    Some((_, n)) => *n += 1.0,
                    None => counts.push((w.clone(), 1.0)),
                }
            }
            Ok(Value::map(counts.into_iter().map(|(k, n)| (k, Value::num(n)))))
        })
        .native("same", |_, _, args| Ok(Value::bool(args[0] == args[1])));
    let script = load_script(&module(&fixtures().modules["objects"]), &[&objects]).unwrap();
    let mut user = script.new_instance(&script.default_class().unwrap(), ()).unwrap();
    assert_eq!(user.call("run", &[]).unwrap(), Value::str("bell X! 6.5 212"));
    let bell = maker.object("Tag", Tag { name: "bell".into() });
    assert_eq!(
        user.call("hold", std::slice::from_ref(&bell)).unwrap(),
        Value::str("bell")
    );
    assert_eq!(
        user.call("again", std::slice::from_ref(&bell)).unwrap(),
        Value::bool(true)
    );
    // the host sets a field of a native class, or empties it
    let other = maker.object("Tag", Tag { name: "other".into() });
    user.set("held", other.clone()).unwrap();
    assert_eq!(user.call("again", &[other]).unwrap(), Value::bool(true));
    let err = user.set("held", Value::str("bell")).unwrap_err();
    assert_eq!(err.to_string(), "User.held is a Tag, not a string");
    user.set("held", Value::null()).unwrap();
    assert_eq!(user.call("again", &[bell]).unwrap(), Value::bool(false));
    let names = Value::map([
        (Value::str("a"), Value::bool(false)),
        (Value::str("b"), Value::bool(true)),
    ]);
    let xs = Value::array(vec![Value::num(1.0), Value::num(2.5)]);
    assert_eq!(user.call("total", &[xs, names]).unwrap(), Value::str("3.5 a+b true"));
    for i in 0..300 {
        user.call("see", &[maker.object("Tag", Tag { name: format!("t{i}") })])
            .unwrap();
    }
    assert_eq!(user.get("last"), Some(Value::str("t299")));
    assert!(
        user.native_count() < 100,
        "the instance still holds {} host objects",
        user.native_count()
    );
}

#[test]
fn classes_satisfy_interfaces_as_go_says() {
    let fx = fixtures();
    let hosts = [test_host(), behaviour_host(), {
        let h = HostModule::new("objects", fx.hosts["objects"].as_str());
        ["tag", "Tag.name", "Tag.shout", "sum", "counts", "same"]
            .into_iter()
            .fold(h, |h, n| h.native(n, |_, _, _| Ok(Value::default())))
    }];
    for c in &fx.satisfies {
        let host = hosts.iter().find(|h| h.name() == c.host).unwrap();
        let script = load_script(&module(&c.module), &[host]).unwrap();
        let interfaces = Interface::parse_all(&fx.interfaces[&c.host].to_string()).unwrap();
        let got = script
            .default_class()
            .unwrap()
            .satisfies(&interfaces[&c.interface])
            .err()
            .unwrap_or_default();
        assert_eq!(got, c.why, "{} against {}", c.module, c.interface);
    }
}

#[test]
fn errors_name_their_module_line_and_column() {
    let fx = fixtures();
    let host = test_host();
    let case = fx.cases.iter().find(|c| c.eval.is_some()).unwrap();
    let (_, _, err) = run_main(&module(&case.module), &host);
    let e = err.unwrap_err();
    let se = e.as_script().unwrap_or_else(|| panic!("{e:?} isn't the script's"));
    assert!(
        se.module.starts_with("script/") && se.line >= 1 && se.col >= 1,
        "{se:?}"
    );
}

#[test]
fn compiled_scripts_run_fast() {
    let script = load_script(&module(&fixtures().modules["churn"]), &[]).unwrap();
    let mut churn = script.new_instance(&script.default_class().unwrap(), ()).unwrap();
    let start = Instant::now();
    for i in 0..100 {
        churn.call("churn", &[Value::num(f64::from(i))]).unwrap();
    }
    // 100 calls of 100 objects and 50 strings each
    assert!(start.elapsed().as_millis() < 2000, "{:?}", start.elapsed());
}

#[test]
fn instances_move_between_threads() {
    fn send<T: Send>(_: &T) {}
    fn share<T: Send + Sync>(_: &T) {}
    let script = load_script(&module(&fixtures().modules["churn"]), &[]).unwrap();
    share(&script);
    let class = script.default_class().unwrap();
    let mut churn = script.new_instance(&class, ()).unwrap();
    send(&churn);
    let label = std::thread::spawn(move || {
        churn.call("churn", &[Value::num(7.0)]).unwrap();
        churn.call("label", &[]).unwrap()
    })
    .join()
    .unwrap();
    assert_eq!(label, Value::str("kept 7"));
}

#[test]
fn resolvers_refuse_what_their_promise_isnt_and_settle_once() {
    let fx = fixtures();
    let host = test_host();
    let case = fx
        .cases
        .iter()
        .find(|c| c.name.ends_with("/assignments take what an await gives"))
        .unwrap();
    let script = load_script(&module(&case.module), &[&host]).unwrap();
    let mut inst = script.instantiate(CaseData::default()).unwrap();
    inst.call_function("main", &[]).unwrap();
    let text = inst.data::<CaseData>().unwrap().resolvers[0].clone();
    let probe = HostModule::new("test", "");
    let err = text
        .reject(&mut inst, probe.object("ProbeError", "x".to_string()))
        .unwrap_err();
    assert_eq!(err.to_string(), "the promise can't fail");
    let err = text.resolve(&mut inst, Value::num(1.0)).unwrap_err();
    assert_eq!(err.to_string(), "a number is no string");
    assert!(text.pending());
    text.resolve(&mut inst, Value::str("hi")).unwrap();
    assert!(!text.pending());
    text.resolve(&mut inst, Value::str("again")).unwrap();
    let n = inst.data::<CaseData>().unwrap().resolvers[1].clone();
    let err = n.reject(&mut inst, probe.object("Probe", "p".to_string())).unwrap_err();
    assert_eq!(err.to_string(), "a Probe is no ProbeError");
    n.resolve(&mut inst, Value::num(7.0)).unwrap();
    assert_eq!(inst.data::<CaseData>().unwrap().logs, ["hi 7 true"]);
    // a resolver settles only the instance whose native made it
    let mut other = script.instantiate(CaseData::default()).unwrap();
    assert!(n.resolve(&mut other, Value::num(1.0)).is_err());
}

/// The scripts "swap-old" and "swap-new" with the natives they use, and the maker of their host's objects.
fn swap_scripts() -> (kiln::Script, kiln::Script, HostModule) {
    let maker = HostModule::new("objects", "");
    let tags = maker.clone();
    let mut host = HostModule::new("objects", fixtures().hosts["objects"].as_str())
        .native("tag", move |_, _, args| {
            let name = args[0].as_str().unwrap().into();
            Ok(tags.object("Tag", Tag { name }))
        })
        .native("Tag.name", |_, this, _| {
            Ok(Value::str(this.payload::<Tag>().unwrap().name.as_str()))
        });
    for name in ["Tag.shout", "sum", "counts", "same"] {
        host = host.native(name, |_, _, _| Ok(Value::null()));
    }
    let load = |name: &str| load_script(&module(&fixtures().modules[name]), &[&host]).unwrap();
    (load("swap-old"), load("swap-new"), maker)
}

#[test]
fn a_newer_script_takes_over_the_values_of_the_running_one() {
    let (was, is, _) = swap_scripts();
    let make = |s: &kiln::Script| s.new_instance(&s.default_class().unwrap(), ()).unwrap();
    let mut old = make(&was);
    old.call("fill", &[]).unwrap();
    // Set from outside in both, so it wasn't changed by the script.
    let mut made = make(&was);
    old.set("speed", Value::num(3.0)).unwrap();
    made.set("speed", Value::num(3.0)).unwrap();
    let mut new = make(&is);
    let kept = new.take_over(&mut old, Some(&mut made)).unwrap();
    // `gone` and `old` have no place, `turned` has another type, and the class of `grown` other fields. `jump`,
    // `speed`, `fixed` and `same` were never changed.
    let want = [
        "count", "secret", "names", "words", "bag", "held", "shown", "mark", "me",
    ];
    assert_eq!(kept, want);
    assert_eq!(new.get("jump"), Some(Value::num(10.0)));
    assert_eq!(new.get("speed"), Some(Value::num(20.0)));
    assert_eq!(new.get("turned"), Some(Value::str("text")));
    assert_eq!(new.get("extra"), Some(Value::str("new")));
    let told = "7 told a+ž one2two0 a apple a pear true bell true true";
    assert_eq!(new.call("tell", &[]).unwrap(), Value::str(told));
    // It is the new one's own: what the old one does no longer shows.
    drop(old);
    assert_eq!(new.call("tell", &[]).unwrap(), Value::str(told));

    // Without the untouched one every field of the same name and type is taken.
    let mut again = make(&is);
    let mut old = make(&was);
    let kept = again.take_over(&mut old, None).unwrap();
    assert!(kept.contains(&"jump".to_string()) && kept.contains(&"fixed".to_string()));
    assert_eq!(again.get("jump"), Some(Value::num(1.0)));
    let err = again.take_over(&mut old, Some(&mut new)).unwrap_err();
    assert_eq!(err.to_string(), "an instance of another script");
    assert_eq!(again.fields()[0], ("extra", "string"));
}

// ---- debugging ----

/// Reads every variable of every call and what is in it, before each statement.
#[derive(Default)]
struct LooksAtAll(AtomicUsize);

impl Debugger for LooksAtAll {
    fn watching(&self) -> bool {
        true
    }

    fn statement(&self, at: &mut Stand<'_, '_>) -> Result<(), String> {
        // The first statements of a long loop say as much as all of them
        if self.0.fetch_add(1, Ordering::Relaxed).is_multiple_of(50) {
            for call in 0..at.calls().len() {
                for v in at.variables(call) {
                    assert!(!v.name.is_empty() && !v.typ.is_empty(), "{v:?}");
                    for p in at.parts(&v, 0, 100) {
                        at.parts(&p, 0, 100);
                    }
                }
            }
        }
        Ok(())
    }
}

type Look = Box<dyn FnMut(&mut Stand<'_, '_>) -> Result<(), String> + Send>;

/// Calls a function before every statement while it is on.
struct Watcher {
    on: AtomicBool,
    look: Mutex<Look>,
}

impl Debugger for Watcher {
    fn watching(&self) -> bool {
        self.on.load(Ordering::Relaxed)
    }

    fn statement(&self, at: &mut Stand<'_, '_>) -> Result<(), String> {
        (self.look.lock().unwrap())(at)
    }
}

/// The fixture "debugged" (debug_test.go) with a function told about its statements.
fn debugged(
    look: impl FnMut(&mut Stand<'_, '_>) -> Result<(), String> + Send + 'static,
) -> (Instance, Arc<Watcher>, DebugInfo) {
    let watcher = Arc::new(Watcher {
        on: AtomicBool::new(true),
        look: Mutex::new(Box::new(look)),
    });
    let host = test_host();
    let bytes = module(&fixtures().modules["debugged"]);
    let script = load_script_debug(&bytes, &[&host], watcher.clone()).unwrap();
    let inst = script
        .new_instance(&script.default_class().unwrap(), CaseData::default())
        .unwrap();
    (inst, watcher, DebugInfo::read(&bytes).unwrap())
}

type Shared<T> = Arc<Mutex<T>>;

/// What a run of `jump(0.5)` tells: the function, the line and the variables with their values.
fn told(at: &Stand<'_, '_>) -> String {
    let calls = at.calls();
    let vars: Vec<String> = at
        .variables(0)
        .iter()
        .filter(|v| v.name != "this")
        .map(|v| format!("{}={}", v.name, v.text))
        .collect();
    let line = at.place().line;
    assert_eq!(at.spot().1, line);
    format!("{}:{line} {}", calls[0].function, vars.join(" "))
        .trim_end()
        .into()
}

#[test]
fn every_statement_is_told_with_its_variables_before_it_runs() {
    let seen: Shared<Vec<String>> = Shared::default();
    let out = seen.clone();
    let (mut inst, watcher, info) = debugged(move |at| {
        out.lock().unwrap().push(told(at));
        Ok(())
    });
    seen.lock().unwrap().clear();
    assert_eq!(inst.call("jump", &[Value::num(0.5)]).unwrap(), Value::num(4.25));
    let lines = std::mem::take(&mut *seen.lock().unwrap());
    let want = [
        "jump:16 dt=0.5",
        "jump:17 dt=0.5 y=0",
        "jump:18 dt=0.5 y=0",
        "jump:20 dt=0.5 y=0",
        "jump:21 dt=0.5 y=0",
        "half:3 x=0.5",
        "half:4 x=0.5 h=0.25",
        "lift:30 n=2",
        "lift:31 n=2 up=4",
        "jump:22 dt=0.5 y=0 t=4.25 i=0",
        "jump:23 dt=0.5 y=0 t=4.25 i=0",
        "jump:24 dt=0.5 t=4.25 i=0 y=0",
        "jump:22 dt=0.5 y=0 t=4.25 i=1",
        "jump:23 dt=0.5 y=0 t=4.25 i=1",
        "jump:24 dt=0.5 t=4.25 i=1 y=10",
        "jump:22 dt=0.5 y=0 t=4.25 i=2",
        "jump:23 dt=0.5 y=0 t=4.25 i=2",
        "jump:24 dt=0.5 t=4.25 i=2 y=20",
        "jump:22 dt=0.5 y=0 t=4.25 i=3",
        "jump:26 dt=0.5 y=0 t=4.25",
        "jump:27 dt=0.5 y=4.25 t=4.25",
    ];
    assert_eq!(lines, want);
    // Every line it can stop at is one it told of or could have
    let stops = info.stop_lines("script/main");
    assert!(
        [16, 17, 18, 20, 21, 22, 23, 24, 26, 27]
            .iter()
            .all(|l| stops.contains(l)),
        "{stops:?}"
    );
    assert!(!stops.contains(&15) && !stops.contains(&19) && !stops.contains(&25));
    assert_eq!(info.stop_lines("script/lib"), [3, 4]);
    assert!(DebugInfo::read(&module(&fixtures().modules["door"])).is_none());
    // Not watching, nothing is told
    watcher.on.store(false, Ordering::Relaxed);
    inst.call("jump", &[Value::num(0.5)]).unwrap();
    assert!(seen.lock().unwrap().is_empty());
}

#[test]
fn a_script_that_stands_shows_its_calls_and_what_is_in_its_variables() {
    let seen: Shared<Vec<String>> = Shared::default();
    let out = seen.clone();
    let (mut inst, ..) = debugged(move |at| {
        let place = at.place();
        let mut out = out.lock().unwrap();
        if place.module == "script/lib" && place.line == 4 {
            assert_eq!((at.calls().len(), at.depth()), (2, 2));
            for (i, c) in at.calls().iter().enumerate() {
                let class = c.class.as_deref().unwrap_or("-");
                out.push(format!("{class}.{} {}:{}", c.function, c.place.module, c.place.line));
                out.push(
                    at.variables(i)
                        .iter()
                        .map(|v| v.name.as_str())
                        .collect::<Vec<_>>()
                        .join(","),
                );
            }
            // The outer call's variables are as they were when it called
            assert_eq!(at.look(1, "this.hop").unwrap().text, "0.5");
            assert_eq!(at.look(0, "this.hop").map(|v| v.text), None);
        }
        if at.calls()[0].function == "fill" && place.line == 40 {
            let this = at.look(0, "this").unwrap();
            assert_eq!((this.shape, this.text.as_str()), (Shape::Object, "Hero"));
            for v in at.parts(&this, 0, 100) {
                out.push(format!("{}: {} = {}", v.name, v.typ, v.text));
            }
            for path in [
                "this.bag[0].next.name",
                "this.bag[1].next",
                "this.words[one]",
                "this.words.size",
                "this.bag.length",
            ] {
                out.push(format!("{path} = {}", at.look(0, path).unwrap().text));
            }
            for path in [
                "this.bag[2]",
                "this.gone",
                "nothing",
                "this.bag[1].next.name",
                "this..x",
                "",
            ] {
                assert!(at.look(0, path).is_none(), "{path}");
            }
            let bag = at.look(0, "this.bag").unwrap();
            assert_eq!(at.parts(&bag, 1, 5).len(), 1);
        }
        Ok(())
    });
    inst.call("jump", &[Value::num(0.5)]).unwrap();
    inst.call("fill", &[]).unwrap();
    let want = [
        "-.half script/lib:4",
        "x,h",
        "Hero.jump script/main:21",
        "dt,y,this",
        "pace: number = 34.5",
        "hop: number = 0.5",
        r#"title: string = "shield""#,
        "bag: Item[] = 2 items",
        "words: Map<string, number> = 1 entry",
        r#"this.bag[0].next.name = "shield""#,
        "this.bag[1].next = null",
        "this.words[one] = 1",
        "this.words.size = 1",
        "this.bag.length = 2",
    ];
    assert_eq!(*seen.lock().unwrap(), want);
}

#[test]
fn conditions_and_messages_have_the_values_of_where_the_script_stands() {
    let seen: Shared<Vec<String>> = Shared::default();
    let out = seen.clone();
    let eval = |at: &Stand<'_, '_>, text: &str| match at.eval(0, &Watch::parse(text).unwrap()) {
        Ok(v) => v.to_string(),
        Err(e) => format!("error: {e}"),
    };
    let (mut inst, _, info) = debugged(move |at| {
        if at.place().line == 24 && at.place().module == "script/main" {
            let mut out = out.lock().unwrap();
            out.push(eval(at, "i == 1 && this.pace > 4"));
            out.push(eval(at, "y + dt * 2"));
            if out.len() == 2 {
                out.push(eval(at, r#"this.title + " y""#));
                out.push(eval(at, "this.bag > 1"));
                out.push(eval(at, "gone > 1"));
                let m = Message::parse("i is {i} of {this.bag}, {i + 1} next; {this.title}, {gone}").unwrap();
                out.push(at.message(0, &m));
            }
        }
        Ok(())
    });
    inst.call("jump", &[Value::num(0.5)]).unwrap();
    let want = [
        "false",
        "1",
        r#"a "hero" y"#,
        "error: this.bag is 0 items, not a number, string or bool",
        "error: there is no gone here",
        r#"i is 0 of 0 items, 1 next; a "hero", (there is no gone here)"#,
        "true",
        "11",
        "false",
        "21",
    ];
    assert_eq!(*seen.lock().unwrap(), want);

    // What can't be right is known before the script runs
    let check = |line: i32, text: &str| info.check_watch("script/main", line, &Watch::parse(text).unwrap());
    assert_eq!(check(24, "i == 1 && this.bag[0].next.name == \"x\""), Ok(()));
    assert_eq!(check(24, "this.pase > 1"), Err("Hero has no field pase".into()));
    assert_eq!(check(27, "i == 1"), Err("there is no i here".into()));
    assert_eq!(check(24, "this.pace.x > 1"), Err("number has no x".into()));
    let half = info.check_watch("script/lib", 3, &Watch::parse("this.x > 1").unwrap());
    assert_eq!(half, Err("there is no this in a function".into()));
    assert!(Watch::parse("this.pace >").is_err());
    assert!(!Watch::parse("this.pace = 1").unwrap_err().contains("v0_"));
    assert!(Message::parse("i is {i").is_err());
    let m = Message::parse("i is {j}").unwrap();
    assert_eq!(
        info.check_message("script/main", 24, &m),
        Err("there is no j here".into())
    );
}

#[test]
fn a_call_ends_with_the_debuggers_error_and_the_script_runs_on() {
    let (mut inst, watcher, _) = debugged(|at| {
        if at.calls()[0].function == "lift" {
            return Err("stopped by hand".into());
        }
        Ok(())
    });
    let err = inst.call("jump", &[Value::num(0.5)]).unwrap_err();
    assert_eq!(err.to_string(), "script/main:30:11: stopped by hand");
    watcher.on.store(false, Ordering::Relaxed);
    assert!(inst.call("jump", &[Value::num(0.5)]).is_ok());
    // An error of the script's own is as ever
    watcher.on.store(true, Ordering::Relaxed);
    let err = inst.call("broken", &[]).unwrap_err();
    assert!(err.to_string().ends_with("name of null"), "{err}");
}

#[test]
fn an_async_method_is_told_before_and_after_it_waits() {
    let seen: Shared<Vec<String>> = Shared::default();
    let out = seen.clone();
    let (mut inst, ..) = debugged(move |at| {
        // The outside of the async function isn't a call of its own
        assert_eq!(at.calls().len(), 1, "{:?}", at.calls());
        out.lock().unwrap().push(told(at));
        Ok(())
    });
    seen.lock().unwrap().clear();
    inst.call("wait", &[Value::num(2.0)]).unwrap();
    assert_eq!(*seen.lock().unwrap(), ["wait:43 n=2", "wait:44 n=2 before=3"]);
    let next = inst.data_mut::<CaseData>().unwrap().pending.pop_front().unwrap();
    next(&mut inst).unwrap();
    let after = seen.lock().unwrap().split_off(2);
    assert_eq!(
        after,
        [
            "wait:45 n=2 before=3 got=3 err=null",
            "wait:46 n=2 before=3 got=3 err=null after=5"
        ]
    );
}

#[test]
fn a_script_may_stand_while_other_threads_go_on() {
    let (say, hear) = std::sync::mpsc::channel::<String>();
    let (go, wait) = std::sync::mpsc::channel::<()>();
    let (mut inst, ..) = debugged(move |at| {
        if at.place().line == 26 {
            say.send(at.look(0, "this.pace").unwrap().text).unwrap();
            wait.recv().unwrap();
        }
        Ok(())
    });
    let game = std::thread::spawn(move || inst.call("jump", &[Value::num(0.5)]).unwrap());
    assert_eq!(hear.recv().unwrap(), "34.5");
    assert!(!game.is_finished());
    go.send(()).unwrap();
    assert_eq!(game.join().unwrap(), Value::num(4.25));
}
