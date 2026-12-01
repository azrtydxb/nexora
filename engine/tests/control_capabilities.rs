use nexora_engine::control::{SUPPORTED_CAPABILITIES, check_required_capabilities};
use nexora_engine::proto::ConfigSnapshot;

fn snap(required: &[&str]) -> ConfigSnapshot {
    ConfigSnapshot {
        version: 7,
        required_capabilities: required.iter().map(|c| (*c).to_owned()).collect(),
        ..Default::default()
    }
}

#[test]
fn engine_advertises_split_dns() {
    assert!(SUPPORTED_CAPABILITIES.contains(&"split_dns.v1"));
}

#[test]
fn snapshot_without_requirements_is_accepted() {
    assert!(check_required_capabilities(&snap(&[])).is_ok());
}

#[test]
fn known_capability_is_accepted() {
    assert!(check_required_capabilities(&snap(&["split_dns.v1"])).is_ok());
}

#[test]
fn unknown_capability_is_rejected_and_named() {
    let err = check_required_capabilities(&snap(&["split_dns.v1", "future.v9"])).unwrap_err();
    assert!(err.contains("future.v9"), "{err}");
    assert!(!err.contains("split_dns.v1"), "{err}");
}
