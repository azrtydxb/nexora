//! Split-horizon answering through the real listeners: the view is chosen from the transport source
//! address on UDP and TCP, an unavailable view answers SERVFAIL and counts a selection failure.
//!
//! Clients bind to distinct addresses of 127.0.0.0/8 (all local on Linux).

use hickory_proto::op::{Message, MessageType, OpCode, Query, ResponseCode};
use hickory_proto::rr::{Name, RData, RecordType};
use hickory_proto::serialize::binary::{BinDecodable, BinEncodable};
use nexora_engine::bootstrap::Bootstrap;
use nexora_engine::proto::*;
use nexora_engine::server::tls::CertStore;
use nexora_engine::server::{Shared, spawn_workers};
use nexora_engine::snapshot::{ApplyOutcome, DirBlobs, apply};
use sha2::Digest;
use std::io::{Read, Write};
use std::net::{IpAddr, SocketAddr, TcpStream, UdpSocket};
use std::sync::Arc;
use std::sync::atomic::Ordering;
use std::time::Duration;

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

fn view(id: &str, name: &str, cidrs: &[&str], image: Option<&BlobRef>) -> AuthZone {
    AuthZone {
        name: "example.test.".into(),
        kind: AuthZoneKind::Primary as i32,
        serial: if image.is_some() { 2026091301 } else { 0 },
        image: image.cloned(),
        image_serial: if image.is_some() { 2026091301 } else { 0 },
        zone_id: id.into(),
        family_id: "fam".into(),
        view_name: name.into(),
        match_cidrs: cidrs.iter().map(|c| (*c).into()).collect(),
        state: if image.is_some() {
            AuthViewState::Active as i32
        } else {
            AuthViewState::Unavailable as i32
        },
        config_revision: 1,
        ..Default::default()
    }
}

/// Default (the data of `FULL`), `internal` 127.0.0.0/24, `lab` 127.0.0.3/32 and an unavailable
/// `dead` 127.0.0.9/32, both nested inside `internal`.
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
        acl_allow_cidrs: vec!["127.0.0.0/8".into()],
        filter: Some(FilterConfig {
            block_mode: BlockMode::NullIp as i32,
            block_ttl: 60,
            ..Default::default()
        }),
        telemetry: Some(TelemetryConfig::default()),
        auth_zones: vec![
            view("def", "", &[], Some(&def)),
            view("int", "internal", &["127.0.0.0/24"], Some(&internal)),
            view("lab", "lab", &["127.0.0.3/32"], Some(&lab)),
            view("dead", "dead", &["127.0.0.9/32"], None),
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

fn udp(server: SocketAddr, from: &str, name: &str) -> Message {
    let c = UdpSocket::bind(format!("{from}:0")).unwrap();
    c.set_read_timeout(Some(Duration::from_secs(3))).unwrap();
    c.send_to(&query(name), server).unwrap();
    let mut buf = [0u8; 4096];
    let (n, _) = c.recv_from(&mut buf).unwrap();
    Message::from_bytes(&buf[..n]).unwrap()
}

fn tcp(server: SocketAddr, from: &str, name: &str) -> Message {
    let sock = socket2::Socket::new(
        socket2::Domain::IPV4,
        socket2::Type::STREAM,
        Some(socket2::Protocol::TCP),
    )
    .unwrap();
    let src: IpAddr = from.parse().unwrap();
    sock.bind(&SocketAddr::new(src, 0).into()).unwrap();
    sock.connect(&server.into()).unwrap();
    let mut s: TcpStream = sock.into();
    s.set_read_timeout(Some(Duration::from_secs(3))).unwrap();
    let q = query(name);
    s.write_all(&(q.len() as u16).to_be_bytes()).unwrap();
    s.write_all(&q).unwrap();
    let mut len = [0u8; 2];
    s.read_exact(&mut len).unwrap();
    let mut buf = vec![0u8; u16::from_be_bytes(len) as usize];
    s.read_exact(&mut buf).unwrap();
    Message::from_bytes(&buf).unwrap()
}

fn a_records(m: &Message) -> Vec<[u8; 4]> {
    let mut v: Vec<[u8; 4]> = m
        .answers
        .iter()
        .filter_map(|r| match &r.data {
            RData::A(a) => Some(a.0.octets()),
            _ => None,
        })
        .collect();
    v.sort();
    v
}

#[test]
fn clients_get_their_own_view_over_udp_and_tcp() {
    let (srv, shared) = start();
    // 127.1.0.1 is outside every CIDR: default. 127.0.0.2: internal. 127.0.0.3: lab (the longest
    // prefix, nested inside internal).
    let base = a_records(&udp(srv, "127.1.0.1", "www.example.test."));
    assert_eq!(base.len(), 2);
    let internal = a_records(&udp(srv, "127.0.0.2", "www.example.test."));
    let lab = a_records(&udp(srv, "127.0.0.3", "www.example.test."));
    assert_ne!(base, internal);
    assert_ne!(base, lab);
    assert_ne!(internal, lab);
    for _ in 0..3 {
        // Alternating clients never see each other's answer (no reusable answer cache).
        assert_eq!(a_records(&udp(srv, "127.0.0.3", "www.example.test.")), lab);
        assert_eq!(a_records(&tcp(srv, "127.1.0.1", "www.example.test.")), base);
        assert_eq!(
            a_records(&tcp(srv, "127.0.0.2", "www.example.test.")),
            internal
        );
        assert_eq!(a_records(&tcp(srv, "127.0.0.3", "www.example.test.")), lab);
        assert_eq!(
            a_records(&udp(srv, "127.0.0.2", "www.example.test.")),
            internal
        );
    }
    assert_eq!(
        shared
            .metrics
            .auth
            .view_select_failures
            .load(Ordering::Relaxed),
        0
    );
}

#[test]
fn an_unavailable_view_answers_servfail_not_the_default() {
    let (srv, shared) = start();
    for r in [
        udp(srv, "127.0.0.9", "www.example.test."),
        tcp(srv, "127.0.0.9", "www.example.test."),
    ] {
        assert_eq!(r.metadata.response_code, ResponseCode::ServFail);
        assert!(r.answers.is_empty());
    }
    assert_eq!(
        shared
            .metrics
            .auth
            .view_select_failures
            .load(Ordering::Relaxed),
        2
    );
    // The neighbours keep answering.
    assert_eq!(
        a_records(&udp(srv, "127.0.0.8", "www.example.test.")).len(),
        2
    );
}
