//! Split-horizon families through `snapshot::apply`: the candidate runtime is complete before the
//! swap, so an invalid family keeps the previous one.

use arc_swap::ArcSwap;
use nexora_engine::proto::*;
use nexora_engine::runtime::Runtime;
use nexora_engine::snapshot::{self, ApplyOutcome, DirBlobs};
use sha2::{Digest, Sha256};
use std::sync::Arc;

const FULL: &[u8] = include_bytes!("../../testdata/nzf/basic-full.nzf");
const ORIGIN: &[u8] = b"\x07example\x04test\x00";

fn blob(dir: &std::path::Path) -> BlobRef {
    let z = zstd::encode_all(FULL, 3).unwrap();
    let sha = hex::encode(Sha256::digest(&z));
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
        ..Default::default()
    }
}

fn snap(version: u64, zones: Vec<AuthZone>) -> ConfigSnapshot {
    ConfigSnapshot {
        version,
        resolver: Some(ResolverConfig {
            strategy: UpstreamStrategy::Ordered as i32,
            ..Default::default()
        }),
        cache: Some(CacheConfig {
            max_bytes: 4 << 20,
            max_ttl: 86400,
            negative_max_ttl: 3600,
            ..Default::default()
        }),
        filter: Some(FilterConfig {
            block_mode: BlockMode::NullIp as i32,
            block_ttl: 60,
            ..Default::default()
        }),
        telemetry: Some(TelemetryConfig::default()),
        auth_zones: zones,
        ..Default::default()
    }
}

fn reason(o: ApplyOutcome) -> String {
    match o {
        ApplyOutcome::Rejected { reason, .. } => reason,
        other => panic!("expected rejection, got {other:?}"),
    }
}

#[test]
fn an_invalid_family_keeps_the_previous_runtime() {
    let dir = tempfile::tempdir().unwrap();
    let img = blob(dir.path());
    let blobs = DirBlobs {
        dir: dir.path().into(),
    };
    let cur = ArcSwap::from_pointee(Runtime::initial());
    let good = vec![
        view("a", "", &[], &img),
        view("b", "internal", &["10.0.0.0/8"], &img),
    ];
    assert!(matches!(
        snapshot::apply(&cur, snap(1, good.clone()), &blobs, None),
        ApplyOutcome::Applied { version: 1, .. }
    ));
    assert_eq!(cur.load().auth.view_count(), 2);

    let mut two_defaults = good.clone();
    two_defaults[1].view_name.clear();
    two_defaults[1].match_cidrs.clear();
    let mut dup_prefix = good.clone();
    dup_prefix.push(view("c", "other", &["10.1.0.0/8"], &img));
    let mut mapped = good.clone();
    mapped[1].match_cidrs = vec!["::ffff:10.0.0.0/104".into()];
    let partial = vec![good[1].clone()];
    for (i, zones) in [two_defaults, dup_prefix, mapped, partial]
        .into_iter()
        .enumerate()
    {
        let r = reason(snapshot::apply(
            &cur,
            snap(2 + i as u64, zones),
            &blobs,
            None,
        ));
        assert!(!r.is_empty());
        let rt = cur.load();
        assert_eq!(
            rt.version, 1,
            "case {i}: the previous runtime keeps serving"
        );
        assert_eq!(rt.auth.view_count(), 2);
        assert!(rt.auth.family(ORIGIN).unwrap().is_split());
    }
}

#[test]
fn a_default_only_snapshot_applies_as_before() {
    let dir = tempfile::tempdir().unwrap();
    let img = blob(dir.path());
    let blobs = DirBlobs {
        dir: dir.path().into(),
    };
    let cur = ArcSwap::from_pointee(Runtime::initial());
    let mut z = view("", "", &[], &img);
    z.family_id.clear();
    assert!(matches!(
        snapshot::apply(&cur, snap(1, vec![z.clone()]), &blobs, None),
        ApplyOutcome::Applied { .. }
    ));
    let rt = cur.load_full();
    let f = rt.auth.family(ORIGIN).unwrap();
    assert!(f.matcher.is_none());
    assert_eq!(rt.auth_changed.len(), 1);
    assert!(matches!(
        snapshot::apply(&cur, snap(2, vec![z]), &blobs, None),
        ApplyOutcome::Applied { .. }
    ));
    let next = cur.load();
    assert!(Arc::ptr_eq(
        &next.auth.family(ORIGIN).unwrap().default,
        &f.default
    ));
    assert!(next.auth_changed.is_empty());
}
