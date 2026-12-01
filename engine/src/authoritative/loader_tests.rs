use super::loader::{LoadError, load, validate};
use super::set::AuthSet;
use super::zone_tests::{DELTA, FULL};
use crate::proto;
use crate::snapshot::{BlobSource, SnapshotError};
use sha2::{Digest, Sha256};
use std::cell::RefCell;
use std::collections::HashMap;

struct MapBlobs {
    blobs: HashMap<String, Vec<u8>>,
    read: RefCell<Vec<String>>,
}

impl MapBlobs {
    fn new(raws: &[&[u8]]) -> (Self, Vec<proto::BlobRef>) {
        let mut blobs = HashMap::new();
        let mut refs = Vec::new();
        for raw in raws {
            let data = zstd::bulk::compress(raw, 3).unwrap();
            let sha = hex::encode(Sha256::digest(&data));
            refs.push(proto::BlobRef {
                sha256: sha.clone(),
                size: data.len() as u64,
                name: String::new(),
            });
            blobs.insert(sha, data);
        }
        (
            MapBlobs {
                blobs,
                read: RefCell::new(Vec::new()),
            },
            refs,
        )
    }
}

impl BlobSource for MapBlobs {
    fn read(&self, r: &proto::BlobRef) -> Result<Vec<u8>, SnapshotError> {
        self.read.borrow_mut().push(r.sha256.clone());
        self.blobs
            .get(&r.sha256)
            .cloned()
            .ok_or_else(|| SnapshotError::Blob {
                sha256: r.sha256.clone(),
                reason: "blob not present".into(),
            })
    }
}

fn zone_msg(
    serial: u32,
    image: &proto::BlobRef,
    deltas: Vec<proto::ZoneDelta>,
    offset: u32,
) -> proto::AuthZone {
    proto::AuthZone {
        name: "example.test.".into(),
        kind: proto::AuthZoneKind::Primary as i32,
        serial,
        image: Some(image.clone()),
        image_serial: 2026091301,
        deltas,
        image_delta_offset: offset,
        ..Default::default()
    }
}

#[test]
fn second_version_is_applied_as_a_delta_without_reading_the_image() {
    let (blobs, refs) = MapBlobs::new(&[FULL, DELTA]);
    let v1 = vec![zone_msg(2026091301, &refs[0], vec![], 0)];
    validate(&v1).unwrap();
    let first = load(&AuthSet::empty(), &v1, &blobs).unwrap();
    assert_eq!((first.counts.full, first.counts.delta), (1, 0));
    assert_eq!(first.changed.len(), 1);

    let d = proto::ZoneDelta {
        from_serial: 2026091301,
        to_serial: 2026091302,
        blob: Some(refs[1].clone()),
    };
    let v2 = vec![zone_msg(2026091302, &refs[0], vec![d], 0)];
    validate(&v2).unwrap();
    blobs.read.borrow_mut().clear();
    let second = load(&first.set, &v2, &blobs).unwrap();
    assert_eq!((second.counts.full, second.counts.delta), (0, 1));
    assert_eq!(*blobs.read.borrow(), vec![refs[1].sha256.clone()]);
    let z = &second
        .set
        .family(b"\x07example\x04test\x00")
        .unwrap()
        .default;
    assert_eq!(z.serial(), 2026091302);
    assert_eq!(z.deltas.len(), 1, "IXFR history retained");

    let third = load(&second.set, &v2, &blobs).unwrap();
    assert_eq!(third.counts.reused, 1);
    assert!(third.changed.is_empty());
}

#[test]
fn fresh_engine_builds_from_image_plus_deltas() {
    let (blobs, refs) = MapBlobs::new(&[FULL, DELTA]);
    let d = proto::ZoneDelta {
        from_serial: 2026091301,
        to_serial: 2026091302,
        blob: Some(refs[1].clone()),
    };
    let loaded = load(
        &AuthSet::empty(),
        &[zone_msg(2026091302, &refs[0], vec![d], 0)],
        &blobs,
    )
    .unwrap();
    assert_eq!(loaded.counts.full, 1);
    assert_eq!(
        loaded
            .set
            .family(b"\x07example\x04test\x00")
            .unwrap()
            .default
            .serial(),
        2026091302
    );
}

#[test]
fn missing_blob_and_broken_chain_are_rejected() {
    let (blobs, mut refs) = MapBlobs::new(&[FULL]);
    let good = refs[0].clone();
    refs[0].sha256 = "0".repeat(64);
    assert!(matches!(
        load(
            &AuthSet::empty(),
            &[zone_msg(2026091301, &refs[0], vec![], 0)],
            &blobs
        ),
        Err(LoadError::Blob(_))
    ));
    let gap = proto::ZoneDelta {
        from_serial: 2026091300,
        to_serial: 2026091302,
        blob: Some(good.clone()),
    };
    assert!(validate(&[zone_msg(2026091302, &good, vec![gap], 0)]).is_err());
    let mut dup = vec![zone_msg(2026091301, &good, vec![], 0)];
    dup.push(dup[0].clone());
    assert!(validate(&dup).is_err(), "duplicate zone names");
}

#[test]
fn transfer_policy_and_notify_targets_follow_the_snapshot_without_a_serial_change() {
    let (blobs, refs) = MapBlobs::new(&[FULL]);
    let v1 = vec![zone_msg(2026091301, &refs[0], vec![], 0)];
    let first = load(&AuthSet::empty(), &v1, &blobs).unwrap();
    let z1 = first
        .set
        .family(b"\x07example\x04test\x00")
        .unwrap()
        .default
        .clone();
    assert!(z1.transfer_allow.is_empty() && z1.notify.is_empty());

    let mut v2 = v1.clone();
    v2[0].transfer = Some(proto::TransferPolicy {
        allow_cidrs: vec!["127.0.0.1/32".into()],
        tsig_key: "xfr-key.".into(),
    });
    v2[0].notify = vec![proto::NotifyTarget {
        address: "127.0.0.1:5300".into(),
        tsig_key: String::new(),
    }];
    validate(&v2).unwrap();
    let second = load(&first.set, &v2, &blobs).unwrap();
    assert_eq!(second.counts.reused, 1);
    assert!(second.changed.is_empty(), "same serial: nothing to notify");
    let z2 = &second
        .set
        .family(b"\x07example\x04test\x00")
        .unwrap()
        .default;
    assert_eq!(
        z2.transfer_allow,
        vec!["127.0.0.1/32".parse::<ipnet::IpNet>().unwrap()]
    );
    assert_eq!(z2.transfer_key.as_deref(), Some(&b"\x07xfr-key\x00"[..]));
    assert_eq!(z2.notify, vec![("127.0.0.1:5300".parse().unwrap(), None)]);

    let mut bad = v2.clone();
    bad[0].notify[0].tsig_key = "no-dot".into();
    assert!(validate(&bad).is_err());

    let mut v3 = v2.clone();
    v3[0].kind = proto::AuthZoneKind::Secondary as i32;
    v3[0].primaries = vec!["192.0.2.1:53".into(), "192.0.2.2:53".into()];
    v3[0].primary_tsig_keys = vec!["XFR-key.".into(), String::new()];
    validate(&v3).unwrap();
    let third = load(&second.set, &v3, &blobs).unwrap();
    let z3 = &third
        .set
        .family(b"\x07example\x04test\x00")
        .unwrap()
        .default;
    assert_eq!(
        z3.primaries,
        vec![
            (
                "192.0.2.1:53".parse().unwrap(),
                Some(b"\x07xfr-key\x00".to_vec().into_boxed_slice())
            ),
            ("192.0.2.2:53".parse().unwrap(), None),
        ]
    );
    let mut uneven = v3.clone();
    uneven[0].primary_tsig_keys.pop();
    assert!(validate(&uneven).is_err(), "one key name per primary");
}

// ---- split-horizon families ----

const ORIGIN: &[u8] = b"\x07example\x04test\x00";

/// FULL with the first A record's last RDATA octet changed: same origin and serial, other data.
fn variant_image() -> Vec<u8> {
    let mut v = FULL.to_vec();
    let pat = [0u8, 1, 0, 1];
    let hits: Vec<usize> = (0..v.len() - 14)
        .filter(|&i| v[i..i + 4] == pat && v[i + 8..i + 10] == [0, 4])
        .collect();
    assert!(!hits.is_empty(), "an A record");
    for at in hits {
        v[at + 13] ^= 0x55;
    }
    v
}

fn a_rdata(z: &super::zone::Zone) -> Vec<Box<[u8]>> {
    let www = super::name::from_ascii("www.example.test.").unwrap();
    z.node(&www).unwrap().get(super::T_A).unwrap().rdata.clone()
}

fn view(id: &str, name: &str, cidrs: &[&str], image: &proto::BlobRef) -> proto::AuthZone {
    let mut z = zone_msg(2026091301, image, vec![], 0);
    z.zone_id = id.into();
    z.family_id = "fam".into();
    z.view_name = name.into();
    z.match_cidrs = cidrs.iter().map(|c| (*c).into()).collect();
    z.config_revision = 1;
    z
}

fn split(refs: &[proto::BlobRef]) -> Vec<proto::AuthZone> {
    vec![
        view("a", "", &[], &refs[0]),
        view("b", "internal", &["10.0.0.0/8"], &refs[1]),
    ]
}

#[test]
fn duplicate_origins_need_a_common_family_id() {
    let (_, refs) = MapBlobs::new(&[FULL, &variant_image()]);
    validate(&split(&refs)).unwrap();
    let mut no_family = split(&refs);
    no_family.iter_mut().for_each(|z| z.family_id.clear());
    assert!(validate(&no_family).unwrap_err().contains("family_id"));
    let mut mixed = split(&refs);
    mixed[1].family_id = "other".into();
    assert!(validate(&mixed).is_err());
    // The set itself refuses two views of one origin without a family.
    let z = |id: &str| {
        let mut z = super::zone::Zone::from_image(&super::nzf::parse(FULL).unwrap()).unwrap();
        z.ident = std::sync::Arc::new(super::zone::ViewIdent {
            zone_id: id.into(),
            family_id: "".into(),
            view_name: "".into(),
            config_revision: 0,
        });
        std::sync::Arc::new(z)
    };
    assert!(AuthSet::from_zones(vec![z("x"), z("y")]).is_err());
}

#[test]
fn exactly_one_default_per_family() {
    let (_, refs) = MapBlobs::new(&[FULL, &variant_image()]);
    let mut two_defaults = split(&refs);
    two_defaults[1].view_name.clear();
    two_defaults[1].match_cidrs.clear();
    assert!(validate(&two_defaults).unwrap_err().contains("default"));
    let no_default = vec![split(&refs).remove(1)];
    assert!(validate(&no_default).unwrap_err().contains("default"));
    let mut default_with_cidrs = split(&refs);
    default_with_cidrs[0].match_cidrs = vec!["10.1.0.0/16".into()];
    assert!(validate(&default_with_cidrs).is_err());
}

#[test]
fn matcher_and_limit_errors_reject_the_snapshot() {
    let (_, refs) = MapBlobs::new(&[FULL, &variant_image()]);
    let mut dup = split(&refs);
    dup.push(view("c", "other", &["10.0.0.5/8"], &refs[1]));
    assert!(validate(&dup).unwrap_err().contains("matcher"));
    let mut mapped = split(&refs);
    mapped[1].match_cidrs = vec!["::ffff:10.0.0.0/104".into()];
    assert!(validate(&mapped).unwrap_err().contains("mapped"));
    let mut many = split(&refs);
    many[1].match_cidrs = (0..129)
        .map(|i| format!("10.{}.{}.0/24", i / 256, i % 256))
        .collect();
    assert!(validate(&many).is_err(), "129 CIDRs");
    let mut views = split(&refs);
    for i in 0..31 {
        views.push(view(
            &format!("v{i}"),
            &format!("n{i}"),
            &[&format!("172.{i}.0.0/16")],
            &refs[1],
        ));
    }
    assert!(validate(&views).is_err(), "33 views");
    let mut no_id = split(&refs);
    no_id[1].zone_id.clear();
    assert!(validate(&no_id).is_err());
}

#[test]
fn view_b_never_reuses_view_a_even_with_equal_serials() {
    let (blobs, refs) = MapBlobs::new(&[FULL, &variant_image()]);
    let snap = split(&refs);
    validate(&snap).unwrap();
    let first = load(&AuthSet::empty(), &snap, &blobs).unwrap();
    assert_eq!(first.counts.full, 2);
    assert_eq!(first.changed.len(), 2);
    let (a, b) = (first.set.by_id("a").unwrap(), first.set.by_id("b").unwrap());
    assert_eq!(a.serial(), b.serial());
    assert_ne!(a_rdata(a), a_rdata(b));

    // Same snapshot again: each view reuses its own predecessor.
    let again = load(&first.set, &snap, &blobs).unwrap();
    assert_eq!(again.counts.reused, 2);
    assert!(again.changed.is_empty());
    assert_eq!(a_rdata(again.set.by_id("b").unwrap()), a_rdata(b));
    assert_ne!(
        a_rdata(again.set.by_id("b").unwrap()),
        a_rdata(again.set.by_id("a").unwrap())
    );

    // Only view A existed before: B has the same origin and serial but must load its own image.
    let only_a = load(
        &AuthSet::empty(),
        &snap[..1]
            .to_vec()
            .iter()
            .cloned()
            .map(|mut z| {
                z.family_id.clear();
                z
            })
            .collect::<Vec<_>>(),
        &blobs,
    )
    .unwrap();
    let grown = load(&only_a.set, &snap, &blobs).unwrap();
    assert_eq!((grown.counts.full, grown.counts.reused), (1, 1));
    assert_eq!(a_rdata(grown.set.by_id("b").unwrap()), a_rdata(b));
    assert_eq!(grown.changed.len(), 1);
    assert_eq!(&*grown.changed[0].0, "b");
}

#[test]
fn name_fallback_only_without_split_families() {
    let (blobs, refs) = MapBlobs::new(&[FULL, &variant_image()]);
    // An unsplit zone known by an id is continued by an old management plane that sends none.
    let mut with_id = zone_msg(2026091301, &refs[0], vec![], 0);
    with_id.zone_id = "u1".into();
    let first = load(&AuthSet::empty(), &[with_id], &blobs).unwrap();
    let no_id = zone_msg(2026091301, &refs[0], vec![], 0);
    validate(std::slice::from_ref(&no_id)).unwrap();
    let second = load(&first.set, std::slice::from_ref(&no_id), &blobs).unwrap();
    assert_eq!((second.counts.reused, second.counts.full), (1, 0));
    assert!(second.changed.is_empty());

    // The previous family is split: a name alone must not pick one of its views.
    let prev = load(&AuthSet::empty(), &split(&refs), &blobs).unwrap();
    let third = load(&prev.set, std::slice::from_ref(&no_id), &blobs).unwrap();
    assert_eq!((third.counts.reused, third.counts.full), (0, 1));

    // A snapshot with a split family never accepts a zone without an id.
    let mut mixed = split(&refs);
    let mut other = no_id;
    other.name = "other.test.".into();
    mixed.push(other);
    assert!(validate(&mixed).unwrap_err().contains("zone_id"));
}

#[test]
fn by_id_and_select() {
    let (blobs, refs) = MapBlobs::new(&[FULL, &variant_image()]);
    let loaded = load(&AuthSet::empty(), &split(&refs), &blobs).unwrap();
    let set = loaded.set;
    assert_eq!(&*set.by_id("a").unwrap().ident.view_name, "");
    assert_eq!(&*set.by_id("b").unwrap().ident.view_name, "internal");
    assert_eq!(set.by_id("b").unwrap().ident.config_revision, 1);
    assert!(set.by_id("nope").is_none());
    assert_eq!(set.view_count(), 2);
    assert_eq!(set.zones().count(), 2);
    let f = set.family(ORIGIN).unwrap();
    assert_eq!(
        f.select("10.1.2.3".parse().unwrap()).ident.zone_id.as_ref(),
        "b"
    );
    assert_eq!(
        f.select("::ffff:10.1.2.3".parse().unwrap())
            .ident
            .zone_id
            .as_ref(),
        "b"
    );
    assert_eq!(
        f.select("192.0.2.1".parse().unwrap())
            .ident
            .zone_id
            .as_ref(),
        "a"
    );
    assert_eq!(
        f.select("2001:db8::1".parse().unwrap())
            .ident
            .zone_id
            .as_ref(),
        "a"
    );
    assert!(set.heap_bytes() > 0);
}

#[test]
fn select_without_a_matcher_is_the_default() {
    let (blobs, refs) = MapBlobs::new(&[FULL]);
    let loaded = load(
        &AuthSet::empty(),
        &[zone_msg(2026091301, &refs[0], vec![], 0)],
        &blobs,
    )
    .unwrap();
    let f = loaded.set.family(ORIGIN).unwrap();
    assert!(f.matcher.is_none() && !f.is_split());
    for ip in ["10.1.2.3", "2001:db8::1"] {
        assert!(std::sync::Arc::ptr_eq(
            f.select(ip.parse().unwrap()),
            &f.default
        ));
    }
    assert!(loaded.set.by_id("legacy:example.test.").is_some());
}

#[test]
fn unavailable_view_without_an_image_loads_as_servfail_placeholder() {
    let (blobs, refs) = MapBlobs::new(&[FULL, &variant_image()]);
    let mut snap = split(&refs);
    snap[1].state = proto::AuthViewState::Unavailable as i32;
    snap[1].image = None;
    snap[1].image_serial = 0;
    snap[1].serial = 0;
    validate(&snap).unwrap();
    let loaded = load(&AuthSet::empty(), &snap, &blobs).unwrap();
    assert_eq!(
        blobs.read.borrow().len(),
        1,
        "only the available view's image is fetched"
    );
    let b = loaded.set.by_id("b").unwrap();
    assert!(b.is_unavailable() && b.must_servfail());
    let f = loaded.set.family(ORIGIN).unwrap();
    assert!(std::sync::Arc::ptr_eq(
        f.select("10.9.9.9".parse().unwrap()),
        b
    ));
    assert!(!f.default.must_servfail());
    assert_eq!(loaded.changed.len(), 1, "no NOTIFY for an unavailable view");

    // It becomes available: the placeholder is never reused as data.
    let healed = load(&loaded.set, &split(&refs), &blobs).unwrap();
    let b = healed.set.by_id("b").unwrap();
    assert!(!b.is_unavailable());
    assert_eq!(
        a_rdata(b).len(),
        a_rdata(healed.set.by_id("a").unwrap()).len()
    );
    assert_ne!(a_rdata(b), a_rdata(healed.set.by_id("a").unwrap()));

    // An unavailable default-only zone is accepted the same way; an available one needs its image.
    let mut lone = zone_msg(0, &refs[0], vec![], 0);
    lone.image = None;
    assert!(validate(&[lone.clone()]).is_err());
    lone.state = proto::AuthViewState::Unavailable as i32;
    validate(&[lone]).unwrap();
}
