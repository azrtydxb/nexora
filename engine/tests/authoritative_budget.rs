//! The engine's own authoritative memory budget (second check behind management's). One test in
//! its own process because it sets an environment variable.

use arc_swap::ArcSwap;
use nexora_engine::proto::*;
use nexora_engine::runtime::Runtime;
use nexora_engine::snapshot::{self, AUTH_MAX_BYTES_ENV, ApplyOutcome, DirBlobs};
use sha2::{Digest, Sha256};

const FULL: &[u8] = include_bytes!("../../testdata/nzf/basic-full.nzf");

#[test]
fn a_snapshot_over_the_authoritative_budget_is_rejected_and_the_previous_runtime_stays() {
    let dir = tempfile::tempdir().unwrap();
    let z = zstd::encode_all(FULL, 3).unwrap();
    let sha = hex::encode(Sha256::digest(&z));
    std::fs::write(dir.path().join(&sha), &z).unwrap();
    let image = BlobRef {
        sha256: sha,
        size: z.len() as u64,
        name: String::new(),
    };
    let snap = |version: u64, zones: usize| ConfigSnapshot {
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
        auth_zones: (0..zones)
            .map(|i| AuthZone {
                name: "example.test.".into(),
                kind: AuthZoneKind::Primary as i32,
                serial: 2026091301,
                image: Some(image.clone()),
                image_serial: 2026091301,
                zone_id: format!("z{i}"),
                family_id: "fam".into(),
                view_name: if i == 0 {
                    String::new()
                } else {
                    format!("v{i}")
                },
                match_cidrs: if i == 0 {
                    vec![]
                } else {
                    vec![format!("10.{i}.0.0/16")]
                },
                ..Default::default()
            })
            .collect(),
        ..Default::default()
    };
    let blobs = DirBlobs {
        dir: dir.path().into(),
    };
    let cur = ArcSwap::from_pointee(Runtime::initial());
    assert!(matches!(
        snapshot::apply(&cur, snap(1, 1), &blobs, None),
        ApplyOutcome::Applied { .. }
    ));
    let one = cur.load().auth.heap_bytes();
    assert!(one > 0);

    // Room for one view and a bit, not for three.
    // SAFETY: this is the only test of the process and no other thread reads the environment.
    unsafe { std::env::set_var(AUTH_MAX_BYTES_ENV, (one + one / 2).to_string()) };
    let r = match snapshot::apply(&cur, snap(2, 3), &blobs, None) {
        ApplyOutcome::Rejected { reason, .. } => reason,
        other => panic!("expected rejection, got {other:?}"),
    };
    assert!(r.contains("budget"), "{r}");
    assert_eq!(cur.load().version, 1);
    assert_eq!(cur.load().auth.view_count(), 1);

    // Within the budget the same shape applies.
    // SAFETY: this is the only test of the process and no other thread reads the environment.
    unsafe { std::env::set_var(AUTH_MAX_BYTES_ENV, (one * 4).to_string()) };
    assert!(matches!(
        snapshot::apply(&cur, snap(3, 3), &blobs, None),
        ApplyOutcome::Applied { version: 3, .. }
    ));
    assert_eq!(cur.load().auth.view_count(), 3);
}
