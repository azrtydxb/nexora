//! Builds the runtime's [`AuthSet`] from `ConfigSnapshot.auth_zones`: unchanged zones are reused,
//! zones the previous runtime holds advance by their listed deltas, others load from their image.
//! Runs inside `Runtime::build` (control apply, off the query path).

use super::name::from_ascii;
use super::nzf::{self, Kind, NzfError, Parsed};
use super::set::AuthSet;
use super::viewmatch::{MAX_CIDRS_PER_VIEW, MAX_NAMED_VIEWS, ViewMatcher};
use super::zone::{DeltaRecords, LEGACY_ID_PREFIX, ViewIdent, Zone, ZoneError, ZoneId};
use crate::acl::Acl;
use crate::proto;
use crate::snapshot::{BlobSource, SnapshotError, is_sha256_hex};
use std::collections::{HashMap, HashSet};
use std::net::SocketAddr;
use std::sync::Arc;

/// Decompressed NZF1 blob ceiling.
const MAX_ZONE_BLOB: usize = 1 << 30;

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct LoadCounts {
    pub full: u64,
    pub delta: u64,
    pub reused: u64,
}

pub struct Loaded {
    pub set: AuthSet,
    pub counts: LoadCounts,
    /// Id and serial of views that are new or whose serial changed (never UNAVAILABLE views).
    pub changed: Vec<(ZoneId, u32)>,
}

#[derive(Debug, thiserror::Error)]
pub enum LoadError {
    #[error("zone blob: {0}")]
    Blob(SnapshotError),
    #[error("zone {zone}: {err}")]
    Nzf { zone: String, err: NzfError },
    #[error("zone {zone}: {err}")]
    Zone { zone: String, err: ZoneError },
    #[error("{0}")]
    Chain(String),
}

/// Longest accepted zone id.
const MAX_ID_LEN: usize = 128;

/// `^[a-z0-9-]{1,63}$` and not `default`.
fn valid_view_name(n: &str) -> bool {
    (1..=63).contains(&n.len())
        && n != "default"
        && n.bytes()
            .all(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || c == b'-')
}

fn state_of(z: &proto::AuthZone) -> Option<proto::AuthViewState> {
    proto::AuthViewState::try_from(z.state).ok()
}

/// The view is UNAVAILABLE: no image is required.
fn is_unavailable(z: &proto::AuthZone) -> bool {
    state_of(z) == Some(proto::AuthViewState::Unavailable)
}

/// Whether `zones` contains a name listed more than once or a view with a name or a family id.
pub fn has_split_family(zones: &[proto::AuthZone]) -> bool {
    let mut names = HashSet::new();
    zones.iter().any(|z| {
        !z.view_name.is_empty() || !z.family_id.is_empty() || !names.insert(z.name.as_str())
    })
}

/// Family-level rules: one default per family, equal names only inside one family, view and CIDR
/// limits, matcher validity, bound transfer keys. Every view of a family must be listed.
fn validate_families(zones: &[proto::AuthZone]) -> Result<(), String> {
    let mut ids = HashSet::new();
    let mut by_name: HashMap<&str, Vec<&proto::AuthZone>> = HashMap::new();
    let mut family_names: HashMap<&str, &str> = HashMap::new();
    for z in zones {
        if z.zone_id.len() > MAX_ID_LEN || z.family_id.len() > MAX_ID_LEN {
            return Err(format!(
                "auth zone {}: zone_id or family_id too long",
                z.name
            ));
        }
        if z.zone_id.starts_with(LEGACY_ID_PREFIX) {
            return Err(format!(
                "auth zone {}: zone_id must not start with {LEGACY_ID_PREFIX:?}",
                z.name
            ));
        }
        if !z.zone_id.is_empty() && !ids.insert(z.zone_id.as_str()) {
            return Err(format!("auth zone id {} listed twice", z.zone_id));
        }
        by_name.entry(z.name.as_str()).or_default().push(z);
        if !z.family_id.is_empty()
            && let Some(other) = family_names.insert(z.family_id.as_str(), z.name.as_str())
            && other != z.name
        {
            return Err(format!(
                "family {} spans zones {other} and {}",
                z.family_id, z.name
            ));
        }
    }
    let split = has_split_family(zones);
    for (name, views) in &by_name {
        let is_split = views.len() > 1 || views.iter().any(|v| !v.view_name.is_empty());
        if !is_split {
            continue;
        }
        let fam = views[0].family_id.as_str();
        if fam.is_empty() || views.iter().any(|v| v.family_id != fam) {
            return Err(format!(
                "auth zone {name} listed twice without a common family_id"
            ));
        }
        let defaults = views.iter().filter(|v| v.view_name.is_empty()).count();
        if defaults != 1 {
            return Err(format!(
                "auth zone {name}: {defaults} default views; a family needs exactly one"
            ));
        }
        if views.len() - 1 > MAX_NAMED_VIEWS {
            return Err(format!(
                "auth zone {name}: {} views exceed the limit of {} including default",
                views.len(),
                MAX_NAMED_VIEWS + 1
            ));
        }
        let mut view_names = HashSet::new();
        let mut bound = HashSet::new();
        let mut cidrs: Vec<Vec<&String>> = Vec::new();
        for v in views {
            if v.zone_id.is_empty() {
                return Err(format!(
                    "auth zone {name}: every view of a family needs a zone_id"
                ));
            }
            if v.view_name.is_empty() {
                if !v.match_cidrs.is_empty() {
                    return Err(format!(
                        "auth zone {name}: the default view has match_cidrs"
                    ));
                }
            } else {
                if !valid_view_name(&v.view_name) {
                    return Err(format!(
                        "auth zone {name}: view name {:?} must match [a-z0-9-]{{1,63}} and not be \"default\"",
                        v.view_name
                    ));
                }
                if !view_names.insert(v.view_name.as_str()) {
                    return Err(format!(
                        "auth zone {name}: view {} listed twice",
                        v.view_name
                    ));
                }
                if v.match_cidrs.len() > MAX_CIDRS_PER_VIEW {
                    return Err(format!(
                        "auth zone {name} view {}: {} CIDRs exceed the limit of {MAX_CIDRS_PER_VIEW}",
                        v.view_name,
                        v.match_cidrs.len()
                    ));
                }
                cidrs.push(v.match_cidrs.iter().collect());
            }
            for k in &v.transfer_bind_keys {
                if !bound.insert(k.as_str()) {
                    return Err(format!(
                        "auth zone {name}: transfer key {k} is bound to more than one view"
                    ));
                }
            }
        }
        // Order is the snapshot order, which is the order `AuthSet` indexes named views in.
        ViewMatcher::build_from_strs(&cidrs)
            .map_err(|e| format!("auth zone {name}: view matcher: {e}"))?;
    }
    for z in zones {
        if z.view_name.is_empty() && !z.match_cidrs.is_empty() {
            return Err(format!(
                "auth zone {}: match_cidrs on a default view",
                z.name
            ));
        }
        if !z.view_name.is_empty() && z.family_id.is_empty() {
            return Err(format!(
                "auth zone {}: named view without family_id",
                z.name
            ));
        }
        if split && z.zone_id.is_empty() {
            return Err(format!(
                "auth zone {}: zone_id is required when the snapshot has a split family",
                z.name
            ));
        }
    }
    Ok(())
}

/// Structural checks of every hosted zone; a failure rejects the whole snapshot.
pub fn validate(zones: &[proto::AuthZone]) -> Result<(), String> {
    for z in zones {
        let n = &z.name;
        if !n.ends_with('.') || n == "." || n.to_ascii_lowercase() != *n || from_ascii(n).is_none()
        {
            return Err(format!(
                "auth zone {n:?}: name must be absolute, lowercase and not the root"
            ));
        }
        if state_of(z).is_none() {
            return Err(format!("auth zone {n}: unknown view state {}", z.state));
        }
        if !matches!(
            proto::AuthZoneKind::try_from(z.kind),
            Ok(proto::AuthZoneKind::Primary | proto::AuthZoneKind::Secondary)
        ) {
            return Err(format!("auth zone {n}: kind unspecified"));
        }
        let no_data = is_unavailable(z) && z.image.is_none();
        if no_data {
            if !z.deltas.is_empty() {
                return Err(format!("auth zone {n}: deltas without an image"));
            }
        } else {
            match &z.image {
                Some(b) if is_sha256_hex(&b.sha256) => {}
                _ => return Err(format!("auth zone {n}: image blob missing or not 64 hex")),
            }
        }
        for d in &z.deltas {
            if !d.blob.as_ref().is_some_and(|b| is_sha256_hex(&b.sha256)) {
                return Err(format!(
                    "auth zone {n}: delta {}->{} blob missing or not 64 hex",
                    d.from_serial, d.to_serial
                ));
            }
        }
        if z.deltas
            .windows(2)
            .any(|w| w[0].to_serial != w[1].from_serial)
        {
            return Err(format!("auth zone {n}: delta chain is not contiguous"));
        }
        if z.deltas.last().is_some_and(|d| d.to_serial != z.serial) {
            return Err(format!("auth zone {n}: last delta does not end at serial"));
        }
        let offset = z.image_delta_offset as usize;
        if offset > z.deltas.len() {
            return Err(format!("auth zone {n}: image_delta_offset out of range"));
        }
        let on_image = match z.deltas.get(offset) {
            Some(d) => d.from_serial == z.image_serial,
            None => z.image_serial == z.serial,
        };
        if !on_image && !no_data {
            return Err(format!(
                "auth zone {n}: deltas after the image do not start at image_serial"
            ));
        }
        let transfer = z.transfer.as_ref().map_or(&[][..], |t| &t.allow_cidrs[..]);
        if let Some(c) = transfer.iter().find(|c| c.parse::<ipnet::IpNet>().is_err()) {
            return Err(format!("auth zone {n}: transfer CIDR {c:?} invalid"));
        }
        let keys = z
            .transfer
            .iter()
            .map(|t| &t.tsig_key)
            .chain(z.notify.iter().map(|t| &t.tsig_key))
            .chain(&z.update_tsig_keys)
            .chain(&z.primary_tsig_keys)
            .chain(&z.transfer_bind_keys);
        if let Some(k) = keys
            .filter(|k| !k.is_empty())
            .find(|k| !k.ends_with('.') || from_ascii(k).is_none())
        {
            return Err(format!("auth zone {n}: TSIG key name {k:?} invalid"));
        }
        if !z.primary_tsig_keys.is_empty() && z.primary_tsig_keys.len() != z.primaries.len() {
            return Err(format!(
                "auth zone {n}: {} primary TSIG keys for {} primaries",
                z.primary_tsig_keys.len(),
                z.primaries.len()
            ));
        }
        let addrs = z.notify.iter().map(|t| &t.address).chain(&z.primaries);
        for a in addrs {
            if a.parse::<SocketAddr>().is_err() {
                return Err(format!("auth zone {n}: address {a:?} must be ip:port"));
            }
        }
    }
    validate_families(zones)
}

/// The id the loader keys `z` by: its `zone_id`, or the name-derived legacy id.
fn id_of(z: &proto::AuthZone, origin: &[u8]) -> ZoneId {
    if z.zone_id.is_empty() {
        ViewIdent::legacy(origin).zone_id
    } else {
        z.zone_id.as_str().into()
    }
}

/// The previous view `z` continues. Reuse and delta advance are keyed by view id, never by origin
/// or serial: two views of one origin may hold equal serials and different data. Only a zone
/// without an id, in a snapshot without a split family, falls back to its name, and then only to
/// a previous family that was not split either.
fn previous<'p>(
    prev: &'p AuthSet,
    z: &proto::AuthZone,
    origin: &[u8],
    id: &str,
    split: bool,
) -> Option<&'p Arc<Zone>> {
    let by_id = prev
        .by_id(id)
        .filter(|o| o.origin() == origin && !o.placeholder);
    if by_id.is_some() || !z.zone_id.is_empty() || split {
        return by_id;
    }
    prev.family(origin)
        .filter(|f| !f.is_split())
        .map(|f| &f.default)
        .filter(|o| !o.placeholder)
}

/// Builds the set for `zones` (already validated), reusing what `prev` holds.
pub fn load(
    prev: &AuthSet,
    zones: &[proto::AuthZone],
    blobs: &dyn BlobSource,
) -> Result<Loaded, LoadError> {
    let mut counts = LoadCounts::default();
    let mut changed = Vec::new();
    let mut out = Vec::with_capacity(zones.len());
    let split = has_split_family(zones);
    for z in zones {
        let origin: Box<[u8]> = from_ascii(&z.name)
            .ok_or_else(|| LoadError::Chain(format!("auth zone {:?}: bad name", z.name)))?
            .into();
        let id = id_of(z, &origin);
        let old = previous(prev, z, &origin, &id, split);
        if !is_unavailable(z) && old.is_none_or(|o| o.serial() != z.serial) {
            changed.push((id.clone(), z.serial));
        }
        let zone = load_zone(z, &origin, &id, old, blobs, &mut counts)?;
        out.push(zone);
    }
    let set = AuthSet::from_zones(out).map_err(LoadError::Chain)?;
    Ok(Loaded {
        set,
        counts,
        changed,
    })
}

fn same_history(old: &Zone, z: &proto::AuthZone) -> bool {
    old.deltas.len() == z.deltas.len()
        && old
            .deltas
            .iter()
            .zip(&z.deltas)
            .all(|(a, b)| a.from_serial == b.from_serial && a.to_serial == b.to_serial)
}

fn load_zone(
    z: &proto::AuthZone,
    origin: &[u8],
    id: &ZoneId,
    old: Option<&Arc<Zone>>,
    blobs: &dyn BlobSource,
    counts: &mut LoadCounts,
) -> Result<Arc<Zone>, LoadError> {
    let name = &z.name;
    let policy = Policy::of(z, id);
    if is_unavailable(z) && z.image.is_none() {
        let mut zone = Zone::unavailable_placeholder(origin).map_err(|err| zone_err(name, err))?;
        zone.expired = z.expired;
        policy.set(&mut zone);
        return Ok(Arc::new(zone));
    }
    if let Some(old) = old
        && old.serial() == z.serial
        && same_history(old, z)
    {
        counts.reused += 1;
        if old.expired == z.expired && policy.matches(old) {
            return Ok(old.clone());
        }
        let mut zone = (**old).clone();
        zone.expired = z.expired;
        policy.set(&mut zone);
        return Ok(Arc::new(zone));
    }

    // Deltas parsed while loading, kept for the IXFR history.
    let mut parsed_deltas: Vec<Arc<DeltaRecords>> = Vec::new();
    let mut zone = None;
    if let Some(old) = old {
        if old.serial() == z.serial {
            // Same data, different history window.
            counts.reused += 1;
            zone = Some((**old).clone());
        } else if let Some(i) = z.deltas.iter().position(|d| d.from_serial == old.serial()) {
            let mut staged = Vec::new();
            if let Ok(Some(applied)) = apply_deltas(old, &z.deltas[i..], name, blobs, &mut staged) {
                counts.delta += 1;
                parsed_deltas = staged;
                zone = Some(applied);
            }
        }
    }
    let mut zone = match zone {
        Some(zone) => zone,
        None => {
            let image = z
                .image
                .as_ref()
                .ok_or_else(|| LoadError::Chain(format!("auth zone {name}: no image")))?;
            let raw = read(blobs, image, name)?;
            let p = parse(&raw, name)?;
            let base = Zone::from_image(&p).map_err(|err| zone_err(name, err))?;
            if base.origin() != origin {
                return Err(zone_err(name, ZoneError::OriginMismatch));
            }
            if base.serial() != z.image_serial {
                return Err(LoadError::Chain(format!(
                    "auth zone {name}: image serial {} but image_serial {}",
                    base.serial(),
                    z.image_serial
                )));
            }
            let rest = &z.deltas[(z.image_delta_offset as usize).min(z.deltas.len())..];
            let zone = apply_deltas(&base, rest, name, blobs, &mut parsed_deltas)?;
            counts.full += 1;
            zone.unwrap_or(base)
        }
    };
    if zone.serial() != z.serial {
        return Err(LoadError::Chain(format!(
            "auth zone {name}: loaded serial {} but snapshot serial {}",
            zone.serial(),
            z.serial
        )));
    }

    let mut history = Vec::with_capacity(z.deltas.len());
    for d in &z.deltas {
        let known = parsed_deltas
            .iter()
            .chain(old.map_or(&[][..], |o| &o.deltas[..]))
            .find(|r| r.from_serial == d.from_serial && r.to_serial == d.to_serial);
        let rec = match known {
            Some(r) => r.clone(),
            None => {
                let raw = read_delta(blobs, d, name)?;
                let p = parse(&raw, name)?;
                check_delta_header(&p, d, name)?;
                Arc::new(DeltaRecords::from_parsed(&p))
            }
        };
        history.push(rec);
    }
    zone.deltas = history;
    zone.expired = z.expired;
    policy.set(&mut zone);
    Ok(Arc::new(zone))
}

/// A zone's transfer ACL, required transfer key, NOTIFY targets, kind, primaries, UPDATE keys,
/// allow-query ACL, UPDATE source ACL, view identity, bound transfer keys, match CIDRs and
/// availability (already validated).
struct Policy {
    allow: Vec<ipnet::IpNet>,
    key: Option<Box<[u8]>>,
    notify: Vec<(SocketAddr, Option<Box<[u8]>>)>,
    secondary: bool,
    primaries: Vec<(SocketAddr, Option<Box<[u8]>>)>,
    update_keys: Vec<Box<[u8]>>,
    allow_query: Option<Acl>,
    update_allow: Option<Acl>,
    ident: Arc<ViewIdent>,
    bind_keys: Vec<Box<[u8]>>,
    match_cidrs: Vec<ipnet::IpNet>,
    unavailable: bool,
}

/// `None` for an empty list (inherit); the lists are validated by `snapshot::validate`.
fn acl_of(cidrs: &[String]) -> Option<Acl> {
    if cidrs.is_empty() {
        return None;
    }
    Acl::parse(cidrs).ok()
}

/// `None` for an empty name (no key).
fn key_wire(name: &str) -> Option<Box<[u8]>> {
    if name.is_empty() {
        return None;
    }
    from_ascii(&name.to_ascii_lowercase()).map(Vec::into_boxed_slice)
}

impl Policy {
    fn of(z: &proto::AuthZone, id: &ZoneId) -> Policy {
        let transfer = z.transfer.as_ref();
        Policy {
            allow: transfer
                .map(|t| {
                    t.allow_cidrs
                        .iter()
                        .filter_map(|c| c.parse().ok())
                        .collect()
                })
                .unwrap_or_default(),
            key: transfer.and_then(|t| key_wire(&t.tsig_key)),
            notify: z
                .notify
                .iter()
                .filter_map(|t| Some((t.address.parse().ok()?, key_wire(&t.tsig_key))))
                .collect(),
            secondary: z.kind == proto::AuthZoneKind::Secondary as i32,
            primaries: z
                .primaries
                .iter()
                .enumerate()
                .filter_map(|(i, a)| {
                    let key = z.primary_tsig_keys.get(i).and_then(|k| key_wire(k));
                    Some((a.parse().ok()?, key))
                })
                .collect(),
            update_keys: z
                .update_tsig_keys
                .iter()
                .filter_map(|k| key_wire(k))
                .collect(),
            allow_query: acl_of(&z.allow_query_cidrs),
            update_allow: acl_of(&z.update_allow_cidrs),
            ident: Arc::new(ViewIdent {
                zone_id: id.clone(),
                family_id: z.family_id.as_str().into(),
                view_name: z.view_name.as_str().into(),
                config_revision: z.config_revision,
            }),
            bind_keys: z
                .transfer_bind_keys
                .iter()
                .filter_map(|k| key_wire(k))
                .collect(),
            match_cidrs: z
                .match_cidrs
                .iter()
                .filter_map(|c| c.parse::<ipnet::IpNet>().ok())
                .collect(),
            unavailable: is_unavailable(z),
        }
    }

    fn matches(&self, zone: &Zone) -> bool {
        zone.transfer_allow == self.allow
            && zone.transfer_key == self.key
            && zone.notify == self.notify
            && zone.secondary == self.secondary
            && zone.primaries == self.primaries
            && zone.update_keys == self.update_keys
            && zone.allow_query == self.allow_query
            && zone.update_allow == self.update_allow
            && *zone.ident == *self.ident
            && zone.transfer_bind_keys == self.bind_keys
            && zone.match_cidrs == self.match_cidrs
            && zone.unavailable == self.unavailable
    }

    fn set(&self, zone: &mut Zone) {
        zone.transfer_allow = self.allow.clone();
        zone.transfer_key = self.key.clone();
        zone.notify = self.notify.clone();
        zone.secondary = self.secondary;
        zone.primaries = self.primaries.clone();
        zone.update_keys = self.update_keys.clone();
        zone.allow_query = self.allow_query.clone();
        zone.update_allow = self.update_allow.clone();
        zone.ident = self.ident.clone();
        zone.transfer_bind_keys = self.bind_keys.clone();
        zone.match_cidrs = self.match_cidrs.clone();
        zone.unavailable = self.unavailable;
    }
}

/// Applies `deltas` in order to `base` (`None` when there are none); every parsed delta is pushed
/// to `staged`.
fn apply_deltas(
    base: &Zone,
    deltas: &[proto::ZoneDelta],
    name: &str,
    blobs: &dyn BlobSource,
    staged: &mut Vec<Arc<DeltaRecords>>,
) -> Result<Option<Zone>, LoadError> {
    let mut cur: Option<Zone> = None;
    for d in deltas {
        let raw = read_delta(blobs, d, name)?;
        let p = parse(&raw, name)?;
        check_delta_header(&p, d, name)?;
        let next = cur
            .as_ref()
            .unwrap_or(base)
            .apply(&p)
            .map_err(|err| zone_err(name, err))?;
        staged.push(Arc::new(DeltaRecords::from_parsed(&p)));
        cur = Some(next);
    }
    Ok(cur)
}

fn read(blobs: &dyn BlobSource, r: &proto::BlobRef, name: &str) -> Result<Vec<u8>, LoadError> {
    let compressed = blobs.read(r).map_err(LoadError::Blob)?;
    nzf::decompress(&compressed, MAX_ZONE_BLOB).map_err(|err| LoadError::Nzf {
        zone: name.to_owned(),
        err,
    })
}

fn read_delta(
    blobs: &dyn BlobSource,
    d: &proto::ZoneDelta,
    name: &str,
) -> Result<Vec<u8>, LoadError> {
    let blob = d.blob.as_ref().ok_or_else(|| {
        LoadError::Chain(format!(
            "auth zone {name}: delta {}->{} has no blob",
            d.from_serial, d.to_serial
        ))
    })?;
    read(blobs, blob, name)
}

fn parse<'a>(raw: &'a [u8], name: &str) -> Result<Parsed<'a>, LoadError> {
    nzf::parse(raw).map_err(|err| LoadError::Nzf {
        zone: name.to_owned(),
        err,
    })
}

fn check_delta_header(p: &Parsed<'_>, d: &proto::ZoneDelta, name: &str) -> Result<(), LoadError> {
    if p.kind != Kind::Delta || p.from_serial != d.from_serial || p.serial != d.to_serial {
        return Err(LoadError::Chain(format!(
            "auth zone {name}: delta blob does not match {}->{}",
            d.from_serial, d.to_serial
        )));
    }
    Ok(())
}

fn zone_err(name: &str, err: ZoneError) -> LoadError {
    LoadError::Zone {
        zone: name.to_owned(),
        err,
    }
}
