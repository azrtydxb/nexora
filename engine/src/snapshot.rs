//! Snapshot validation, blob verification, persistence and atomic application.

use crate::filter::memory::{self, BuildMemory};
use crate::proto::{BlobRef, ConfigSnapshot, UpstreamProtocol};
use crate::runtime::Runtime;
use arc_swap::ArcSwap;
use prost::Message;
use sha2::{Digest, Sha256};
use std::net::SocketAddr;
use std::path::{Path, PathBuf};
use std::sync::Arc;

pub const SNAPSHOT_FILE: &str = "snapshot.binpb";
/// Environment variable that sets the authoritative memory budget in bytes.
pub const AUTH_MAX_BYTES_ENV: &str = "NEXORA_ENGINE_AUTH_MAX_BYTES";
/// The authoritative memory budget when [`AUTH_MAX_BYTES_ENV`] is unset.
pub const DEFAULT_AUTH_MAX_BYTES: u64 = 4 << 30;
const MIN_CACHE_BYTES: u64 = 1 << 20;
const TIMEOUT_MS: std::ops::RangeInclusive<u32> = 50..=5000;

#[derive(Debug, thiserror::Error)]
pub enum SnapshotError {
    #[error("invalid snapshot: {0}")]
    Invalid(String),
    #[error("blob {sha256}: {reason}")]
    Blob { sha256: String, reason: String },
    #[error("io: {0}")]
    Io(#[from] std::io::Error),
    #[error("decode: {0}")]
    Decode(#[from] prost::DecodeError),
}

pub trait BlobSource {
    fn read(&self, r: &BlobRef) -> Result<Vec<u8>, SnapshotError>;
}

/// Blobs stored as `<dir>/<sha256>`, verified on read.
pub struct DirBlobs {
    pub dir: PathBuf,
}

impl BlobSource for DirBlobs {
    fn read(&self, r: &BlobRef) -> Result<Vec<u8>, SnapshotError> {
        if !is_sha256_hex(&r.sha256) {
            return Err(SnapshotError::Blob {
                sha256: r.sha256.clone(),
                reason: "sha256 must be 64 lowercase hex".into(),
            });
        }
        let bytes = match std::fs::read(self.dir.join(&r.sha256)) {
            Ok(b) => b,
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => {
                return Err(SnapshotError::Blob {
                    sha256: r.sha256.clone(),
                    reason: "blob not present".into(),
                });
            }
            Err(e) => return Err(e.into()),
        };
        verify_blob(r, &bytes)?;
        Ok(bytes)
    }
}

pub fn verify_blob(r: &BlobRef, bytes: &[u8]) -> Result<(), SnapshotError> {
    if bytes.len() as u64 != r.size || hex::encode(Sha256::digest(bytes)) != r.sha256 {
        return Err(SnapshotError::Blob {
            sha256: r.sha256.clone(),
            reason: "sha256 mismatch".into(),
        });
    }
    Ok(())
}

pub fn validate(s: &ConfigSnapshot, applied_version: u64) -> Result<(), SnapshotError> {
    let invalid = |m: String| Err(SnapshotError::Invalid(m));
    if s.version <= applied_version {
        return invalid(format!(
            "version {} is not newer than applied {applied_version}",
            s.version
        ));
    }
    if s.cache.as_ref().map_or(0, |c| c.max_bytes) < MIN_CACHE_BYTES {
        return invalid("cache.max_bytes must be >= 1048576".into());
    }
    crate::acl::Acl::parse(&s.acl_allow_cidrs).map_err(SnapshotError::Invalid)?;
    crate::acl::Acl::parse(&s.authoritative_allow_cidrs)
        .map_err(|e| SnapshotError::Invalid(format!("authoritative_allow_cidrs: {e}")))?;
    for z in &s.auth_zones {
        for (field, cidrs) in [
            ("allow_query_cidrs", &z.allow_query_cidrs),
            ("update_allow_cidrs", &z.update_allow_cidrs),
            ("match_cidrs", &z.match_cidrs),
        ] {
            crate::acl::Acl::parse(cidrs).map_err(|e| {
                SnapshotError::Invalid(format!("auth zone {} {field}: {e}", z.name))
            })?;
        }
    }
    for u in &s.upstreams {
        if !TIMEOUT_MS.contains(&u.timeout_ms) {
            return invalid(format!(
                "upstream {} timeout_ms {} outside 50..=5000",
                u.id, u.timeout_ms
            ));
        }
        match UpstreamProtocol::try_from(u.protocol) {
            Ok(UpstreamProtocol::Udp | UpstreamProtocol::Tcp | UpstreamProtocol::Dot) => {
                if u.address.parse::<SocketAddr>().is_err() {
                    return invalid(format!(
                        "upstream {} address {} must be ip:port",
                        u.id, u.address
                    ));
                }
                if u.protocol == UpstreamProtocol::Dot as i32 && u.tls_server_name.is_empty() {
                    return invalid(format!("upstream {} tls_server_name required", u.id));
                }
            }
            Ok(UpstreamProtocol::Doh) => {
                if !u.doh_url.starts_with("https://") {
                    return invalid(format!("upstream {} doh_url must be https", u.id));
                }
            }
            Ok(UpstreamProtocol::Unspecified) | Err(_) => {
                return invalid(format!("upstream {} protocol unspecified", u.id));
            }
        }
    }
    let blobs = s
        .filter
        .iter()
        .flat_map(|f| {
            f.blocklists
                .iter()
                .chain(&f.allowlists)
                .chain(ref_blobs(&f.blocklist_refs))
                .chain(ref_blobs(&f.allowlist_refs))
        })
        .chain(
            s.policy_groups
                .iter()
                .flat_map(|g| g.blocklists.iter().chain(ref_blobs(&g.blocklist_refs))),
        );
    for b in blobs {
        if !is_sha256_hex(&b.sha256) {
            return invalid(format!("sha256 {} must be 64 lowercase hex", b.sha256));
        }
    }
    crate::filter::lists::SnapshotLists::collect(s).map_err(SnapshotError::Invalid)?;
    crate::snapshot_m3::validate_m3(s).map_err(SnapshotError::Invalid)?;
    crate::authoritative::loader::validate(&s.auth_zones).map_err(SnapshotError::Invalid)?;
    crate::server::odoh::OdohRuntime::build(s.odoh.as_ref())
        .map_err(crate::runtime::odoh_invalid)?;
    if let Some(m) = &s.mdns {
        crate::mdns::validate(m).map_err(crate::runtime::mdns_invalid)?;
    }
    Ok(())
}

fn ref_blobs(refs: &[crate::proto::FilterListRef]) -> impl Iterator<Item = &BlobRef> {
    refs.iter().filter_map(|r| r.blob.as_ref())
}

/// The ceiling on the hosted zones' memory (images, journals and view matchers) the engine accepts,
/// a second check behind the management plane's own budget (2 GiB by default; split DNS S-12):
/// `env` (the value of [`AUTH_MAX_BYTES_ENV`]) when it is a positive integer, else
/// [`DEFAULT_AUTH_MAX_BYTES`]. The engine's estimate counts decoded trees, which exceed raw image
/// sizes, so the default is deliberately looser than management's.
pub fn auth_max_bytes(env: Option<&str>) -> u64 {
    env.and_then(|v| v.trim().parse::<u64>().ok())
        .filter(|n| *n > 0)
        .unwrap_or(DEFAULT_AUTH_MAX_BYTES)
}

/// Rejects a runtime whose hosted zones need more than `cap` bytes.
pub fn check_auth_budget(
    set: &crate::authoritative::set::AuthSet,
    cap: u64,
) -> Result<(), SnapshotError> {
    let used = set.heap_bytes();
    if used > cap {
        return Err(SnapshotError::Invalid(format!(
            "hosted zones need {used} bytes (images, journals and view matchers), over the {cap} byte authoritative memory budget"
        )));
    }
    Ok(())
}

/// Also keeps blob names safe to join onto a directory.
pub(crate) fn is_sha256_hex(h: &str) -> bool {
    h.len() == 64
        && h.bytes()
            .all(|c| c.is_ascii_digit() || (b'a'..=b'f').contains(&c))
}

/// Writes `state_dir/snapshot.binpb` atomically ([`crate::statefs::write_atomic`]) unless the file
/// already holds this or a newer version: two engines sharing the state directory during a rolling
/// update both apply the snapshots of the management plane, and the older process must never
/// replace a newer snapshot the other one persisted.
pub fn persist(state_dir: &Path, s: &ConfigSnapshot) -> std::io::Result<()> {
    let _lock = crate::statefs::StateLock::acquire(state_dir)?;
    if let Ok(Some(on_disk)) = load(state_dir)
        && on_disk.version >= s.version
    {
        return Ok(());
    }
    crate::statefs::write_atomic(&state_dir.join(SNAPSHOT_FILE), &s.encode_to_vec())
}

/// The persisted snapshot, or `None` when none was written yet.
pub fn load(state_dir: &Path) -> Result<Option<ConfigSnapshot>, SnapshotError> {
    match load_file(&state_dir.join(SNAPSHOT_FILE)) {
        Err(SnapshotError::Io(e)) if e.kind() == std::io::ErrorKind::NotFound => Ok(None),
        other => other.map(Some),
    }
}

pub fn load_file(path: &Path) -> Result<ConfigSnapshot, SnapshotError> {
    Ok(ConfigSnapshot::decode(std::fs::read(path)?.as_slice())?)
}

#[derive(Debug, PartialEq)]
pub enum ApplyOutcome {
    Applied {
        version: u64,
        persist_error: Option<String>,
    },
    Rejected {
        version: u64,
        reason: String,
    },
}

/// Validates and builds `s`, swaps it in, then persists it. A rejected
/// snapshot leaves `current` untouched; a persist failure is reported but the
/// new runtime stays applied. The filter index build is guarded by the engine's
/// own cgroup memory limit.
pub fn apply(
    current: &ArcSwap<Runtime>,
    s: ConfigSnapshot,
    blobs: &dyn BlobSource,
    state_dir: Option<&Path>,
) -> ApplyOutcome {
    apply_with(
        current,
        s,
        blobs,
        state_dir,
        &BuildMemory::cgroup(memory::CGROUP_DIR),
    )
}

/// [`apply`] with the filter index build memory guard `memory`.
pub fn apply_with(
    current: &ArcSwap<Runtime>,
    s: ConfigSnapshot,
    blobs: &dyn BlobSource,
    state_dir: Option<&Path>,
    memory: &BuildMemory,
) -> ApplyOutcome {
    let version = s.version;
    let previous = current.load_full();
    let built = validate(&s, previous.version)
        .and_then(|()| Runtime::build_with(&s, blobs, Some(&previous), memory));
    let rt = match built {
        Ok(rt) => rt,
        Err(e) => {
            return ApplyOutcome::Rejected {
                version,
                reason: e.to_string(),
            };
        }
    };
    current.store(Arc::new(rt));
    let persist_error = state_dir.and_then(|d| persist(d, &s).err().map(|e| e.to_string()));
    ApplyOutcome::Applied {
        version,
        persist_error,
    }
}

#[cfg(test)]
mod budget_tests {
    use super::*;

    #[test]
    fn auth_budget_default_is_looser_than_managements_two_gib() {
        assert!(auth_max_bytes(None) >= 2 << 30);
        assert_eq!(auth_max_bytes(Some("12345")), 12345);
        assert_eq!(auth_max_bytes(Some("0")), DEFAULT_AUTH_MAX_BYTES);
        assert_eq!(auth_max_bytes(Some("junk")), DEFAULT_AUTH_MAX_BYTES);
    }
}
