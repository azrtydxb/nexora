//! Query-log attribution of authoritative queries: each record carries the identity of the view
//! that answered or refused it; recursive queries carry none. Also checks the OTLP attributes.
//!
//! Clients bind to distinct addresses of 127.0.0.0/8 (all local on Linux).

use hickory_proto::op::{Message, MessageType, OpCode, Query};
use hickory_proto::rr::{Name, RecordType};
use hickory_proto::serialize::binary::{BinDecodable, BinEncodable};
use nexora_engine::bootstrap::Bootstrap;
use nexora_engine::proto::*;
use nexora_engine::server::tls::CertStore;
use nexora_engine::server::{Shared, spawn_workers};
use nexora_engine::snapshot::{ApplyOutcome, DirBlobs, apply};
use nexora_engine::telemetry::otlp::{log_record, spans_for};
use nexora_engine::telemetry::querylog::QueryRecord;
use opentelemetry_proto::tonic::common::v1::{KeyValue, any_value};
use sha2::Digest;
use std::net::{SocketAddr, UdpSocket};
use std::sync::Arc;
use std::time::{Duration, Instant};

const FULL: &[u8] = include_bytes!("../../testdata/nzf/basic-full.nzf");

/// FULL with every A record's last RDATA octet changed: same origin and serial, other data.
fn variant(mask: u8) -> Vec<u8> {
    let mut v = FULL.to_vec();
    let pat = [0u8, 1, 0, 1];
    let hits: Vec<usize> = (0..v.len() - 14)
        .filter(|&i| v[i..i + 4] == pat && v[i + 8..i + 10] == [0, 4])
        .collect();
    assert!(!hits.is_empty(), "an A record");
    for at in hits {
        v[at + 13] ^= mask;
    }
    v
}

fn blob(dir: &std::path::Path, image: &[u8]) -> BlobRef {
    let z = zstd::encode_all(image, 3).unwrap();
    let sha = hex::encode(sha2::Sha256::digest(&z));
    std::fs::write(dir.join(&sha), &z).unwrap();
    BlobRef {
        sha256: sha,
        size: z.len() as u64,
        name: "example.test.@2026091301".into(),
    }
}

fn view(id: &str, name: &str, cidrs: &[&str], image: &BlobRef) -> AuthZone {
    AuthZone {
        name: "example.test.".into(),
        kind: AuthZoneKind::Primary as i32,
        serial: 2026091301,
        image: Some(image.clone()),
        image_serial: 2026091301,
        zone_id: id.into(),
        family_id: "fam".into(),
        view_name: name.into(),
        match_cidrs: cidrs.iter().map(|c| (*c).into()).collect(),
        state: AuthViewState::Active as i32,
        config_revision: 1,
        ..Default::default()
    }
}

/// Default (the data of `FULL`), `internal` 127.0.0.0/24 and `lab` 127.0.0.3/32 (nested inside
/// `internal`, allow-query limited to 10.0.0.0/8 so every client is refused). The recursion ACL
/// admits 127.0.0.0/16 only.
fn start() -> (SocketAddr, Arc<Shared>) {
    let port = std::net::TcpListener::bind("127.0.0.1:0")
        .unwrap()
        .local_addr()
        .unwrap()
        .port();
    let dir = tempfile::tempdir().unwrap().keep();
    let boot: Bootstrap = toml::from_str(&format!(
        "node_name = \"t\"\nstate_dir = \"{}\"\nlisten_udp = [\"127.0.0.1:{port}\"]\nlisten_tcp = [\"127.0.0.1:{port}\"]\nworkers = 2\nstandalone_snapshot = \"x\"\n",
        dir.display()
    ))
    .unwrap();
    let def = blob(&dir, FULL);
    let internal = blob(&dir, &variant(0x11));
    let lab = blob(&dir, &variant(0x22));
    let mut lab_zone = view("lab", "lab", &["127.0.0.3/32"], &lab);
    lab_zone.allow_query_cidrs = vec!["10.0.0.0/8".into()];
    let shared = Shared::new(2);
    let snap = ConfigSnapshot {
        version: 1,
        resolver: Some(ResolverConfig {
            strategy: UpstreamStrategy::Ordered as i32,
            ..Default::default()
        }),
        cache: Some(CacheConfig {
            max_bytes: 8 << 20,
            max_ttl: 86400,
            negative_max_ttl: 3600,
            ..Default::default()
        }),
        acl_allow_cidrs: vec!["127.0.0.0/16".into()],
        filter: Some(FilterConfig {
            block_mode: BlockMode::NullIp as i32,
            block_ttl: 60,
            ..Default::default()
        }),
        telemetry: Some(TelemetryConfig::default()),
        auth_zones: vec![
            view("def", "", &[], &def),
            view("int", "internal", &["127.0.0.0/24"], &internal),
            lab_zone,
        ],
        ..Default::default()
    };
    assert!(matches!(
        apply(&shared.runtime, snap, &DirBlobs { dir: dir.clone() }, None),
        ApplyOutcome::Applied { .. }
    ));
    spawn_workers(shared.clone(), &boot, Arc::new(CertStore::new())).unwrap();
    std::thread::sleep(Duration::from_millis(200));
    (format!("127.0.0.1:{port}").parse().unwrap(), shared)
}

fn query(name: &str) -> Vec<u8> {
    let mut m = Message::new(0x1234, MessageType::Query, OpCode::Query);
    m.metadata.recursion_desired = true;
    m.add_query(Query::query(Name::from_ascii(name).unwrap(), RecordType::A));
    m.to_bytes().unwrap()
}

/// Sends `name` from `from` and returns the record the engine logged for it.
fn logged(srv: SocketAddr, shared: &Shared, from: &str, name: &str) -> QueryRecord {
    while shared.querylog.pop().is_some() {}
    let c = UdpSocket::bind(format!("{from}:0")).unwrap();
    c.set_read_timeout(Some(Duration::from_secs(3))).unwrap();
    c.send_to(&query(name), srv).unwrap();
    let mut buf = [0u8; 4096];
    let (n, _) = c.recv_from(&mut buf).unwrap();
    Message::from_bytes(&buf[..n]).unwrap();
    let end = Instant::now() + Duration::from_secs(3);
    loop {
        if let Some(r) = shared.querylog.pop() {
            return r;
        }
        assert!(Instant::now() < end, "no query-log record");
        std::thread::sleep(Duration::from_millis(5));
    }
}

fn attr<'a>(attrs: &'a [KeyValue], key: &str) -> Option<&'a any_value::Value> {
    attrs
        .iter()
        .find(|kv| kv.key == key)
        .and_then(|kv| kv.value.as_ref())
        .and_then(|v| v.value.as_ref())
}

fn text(attrs: &[KeyValue], key: &str) -> Option<String> {
    match attr(attrs, key)? {
        any_value::Value::StringValue(s) => Some(s.clone()),
        _ => None,
    }
}

fn export(r: &QueryRecord) -> Vec<KeyValue> {
    log_record(r, "", "eng", "", None, "").attributes
}

#[test]
fn a_named_view_logs_its_identity() {
    let (srv, shared) = start();
    let r = logged(srv, &shared, "127.0.0.2", "www.example.test.");
    let id = r.auth_view.as_ref().expect("authoritative view");
    assert_eq!(
        (
            &*id.zone_id,
            &*id.family_id,
            &*id.view_name,
            id.config_revision
        ),
        ("int", "fam", "internal", 1)
    );
    let a = export(&r);
    assert_eq!(text(&a, "nexora.zone.id").as_deref(), Some("int"));
    assert_eq!(text(&a, "nexora.zone.family_id").as_deref(), Some("fam"));
    assert_eq!(text(&a, "nexora.zone.view").as_deref(), Some("internal"));
    assert_eq!(
        attr(&a, "nexora.zone.config_revision"),
        Some(&any_value::Value::IntValue(1))
    );
    // Traces carry the same attribution on the root span.
    let spans = spans_for(&r, [1; 16], "");
    assert_eq!(
        text(&spans[0].attributes, "nexora.zone.view").as_deref(),
        Some("internal")
    );
}

#[test]
fn the_default_view_logs_default() {
    let (srv, shared) = start();
    let r = logged(srv, &shared, "127.0.5.5", "www.example.test.");
    let id = r.auth_view.as_ref().expect("authoritative view");
    assert_eq!((&*id.zone_id, &*id.view_name), ("def", ""));
    let a = export(&r);
    assert_eq!(text(&a, "nexora.zone.id").as_deref(), Some("def"));
    assert_eq!(text(&a, "nexora.zone.view").as_deref(), Some("default"));
}

#[test]
fn a_negative_answer_and_a_refusal_keep_the_view() {
    let (srv, shared) = start();
    let r = logged(srv, &shared, "127.0.0.2", "nope.example.test.");
    assert_eq!(r.rcode, 3, "NXDOMAIN");
    assert_eq!(&*r.auth_view.as_ref().unwrap().view_name, "internal");
    // `lab` only allows 10.0.0.0/8: a refusal still names the view that refused.
    let r = logged(srv, &shared, "127.0.0.3", "www.example.test.");
    assert_eq!(r.rcode, 5, "REFUSED");
    assert_ne!(r.acl_refused, 0);
    assert_eq!(
        text(&export(&r), "nexora.zone.view").as_deref(),
        Some("lab")
    );
}

#[test]
fn a_recursive_query_logs_no_view() {
    let (srv, shared) = start();
    // 127.1.0.1 is outside the recursion ACL: REFUSED before any upstream is used.
    let r = logged(srv, &shared, "127.1.0.1", "elsewhere.invalid.");
    assert_eq!(r.rcode, 5);
    assert!(r.auth_view.is_none());
    assert!(
        export(&r)
            .iter()
            .all(|kv| !kv.key.starts_with("nexora.zone."))
    );
    let spans = spans_for(&r, [1; 16], "");
    assert!(
        spans[0]
            .attributes
            .iter()
            .all(|kv| !kv.key.starts_with("nexora.zone."))
    );
}
