//! The hosted zone families of one runtime, found by longest suffix of the query name.
//!
//! A [`Family`] is every concrete view of one origin: one default view and, for a split-horizon
//! zone, named views selected by the client address through a [`ViewMatcher`]. A zone that is not
//! split is a family of just its default view, with no matcher.

use super::T_DS;
use super::viewmatch::ViewMatcher;
use super::zone::{Zone, ZoneId};
use rustc_hash::FxHashMap;
use std::collections::hash_map::Entry;
use std::net::IpAddr;
use std::sync::Arc;

/// All views of one origin.
pub struct Family {
    /// The view for clients no named view matches; the only view of a zone that is not split.
    pub default: Arc<Zone>,
    /// Named views in matcher order: `named[i]` is matcher view `i + 1`.
    pub named: Box<[Arc<Zone>]>,
    /// `None` when there are no named views.
    pub matcher: Option<ViewMatcher>,
}

impl Family {
    /// The view that serves `client`. Without a matcher this is one `Option` check.
    #[inline]
    pub fn select(&self, client: IpAddr) -> &Arc<Zone> {
        match &self.matcher {
            None => &self.default,
            Some(m) => match m.select(client) {
                0 => &self.default,
                // The matcher is built from `named`, so the index is in range; default is the
                // safe answer if it ever were not.
                i => self.named.get(usize::from(i) - 1).unwrap_or(&self.default),
            },
        }
    }

    /// The default view first, then the named views.
    pub fn views(&self) -> impl Iterator<Item = &Arc<Zone>> {
        std::iter::once(&self.default).chain(self.named.iter())
    }

    /// The family has named views.
    #[inline]
    pub fn is_split(&self) -> bool {
        self.matcher.is_some()
    }
}

#[derive(Default)]
pub struct AuthSet {
    /// Keyed by lowercase wire origin.
    families: FxHashMap<Box<[u8]>, Family>,
    /// Every concrete view by `ViewIdent::zone_id`.
    by_id: FxHashMap<ZoneId, Arc<Zone>>,
}

impl AuthSet {
    pub fn empty() -> AuthSet {
        AuthSet::default()
    }

    /// Groups `zones` into families by origin. Fails when:
    /// - a zone id is listed twice;
    /// - two zones share an origin without a common non-empty `family_id`;
    /// - a family has no default view, or more than one;
    /// - a named view has no (or invalid) match CIDRs, or the matcher rejects them.
    ///
    /// Named views keep their input order.
    pub fn from_zones(zones: Vec<Arc<Zone>>) -> Result<AuthSet, String> {
        let mut by_id: FxHashMap<ZoneId, Arc<Zone>> = FxHashMap::default();
        let mut groups: FxHashMap<Box<[u8]>, Vec<Arc<Zone>>> = FxHashMap::default();
        for z in zones {
            match by_id.entry(z.ident.zone_id.clone()) {
                Entry::Occupied(_) => {
                    return Err(format!(
                        "zone {} is listed twice",
                        String::from_utf8_lossy(z.origin()).escape_default()
                    ));
                }
                Entry::Vacant(e) => e.insert(z.clone()),
            };
            groups.entry(z.origin().into()).or_default().push(z);
        }
        let mut families = FxHashMap::default();
        for (origin, views) in groups {
            let name = super::name::to_ascii(&origin);
            if views.len() > 1 {
                let fam = &views[0].ident.family_id;
                if fam.is_empty() || views.iter().any(|v| v.ident.family_id != *fam) {
                    return Err(format!(
                        "zone {name} is listed twice without a common family id"
                    ));
                }
            }
            let mut default = None;
            let mut named = Vec::new();
            for v in views {
                if v.ident.view_name.is_empty() {
                    if default.replace(v).is_some() {
                        return Err(format!("zone {name} has more than one default view"));
                    }
                } else {
                    named.push(v);
                }
            }
            let Some(default) = default else {
                return Err(format!("zone {name} has views but no default view"));
            };
            let matcher = if named.is_empty() {
                None
            } else {
                let cidrs: Vec<Vec<ipnet::IpNet>> =
                    named.iter().map(|v| v.match_cidrs.clone()).collect();
                Some(
                    ViewMatcher::build(&cidrs)
                        .map_err(|e| format!("zone {name} view matcher: {e}"))?,
                )
            };
            families.insert(
                origin,
                Family {
                    default,
                    named: named.into_boxed_slice(),
                    matcher,
                },
            );
        }
        Ok(AuthSet { families, by_id })
    }

    pub fn is_empty(&self) -> bool {
        self.families.is_empty()
    }

    /// The family whose origin is exactly `lower_origin`.
    pub fn family(&self, lower_origin: &[u8]) -> Option<&Family> {
        self.families.get(lower_origin)
    }

    /// The concrete view with this id.
    pub fn by_id(&self, zone_id: &str) -> Option<&Arc<Zone>> {
        self.by_id.get(zone_id)
    }

    /// The family with the longest origin that `lower` (a lowercase wire name) equals or lies below.
    pub fn find(&self, lower: &[u8]) -> Option<&Family> {
        let mut i = 0usize;
        while i < lower.len() {
            if let Some(f) = self.families.get(&lower[i..]) {
                return Some(f);
            }
            let l = lower[i] as usize;
            if l == 0 {
                return None;
            }
            i += l + 1;
        }
        None
    }

    /// [`find`](Self::find), except that DS at a hosted zone's apex belongs to the hosted parent.
    pub fn find_for_query(&self, lower: &[u8], qtype: u16) -> Option<&Family> {
        let f = self.find(lower)?;
        if qtype == T_DS && f.default.origin() == lower && lower.len() > 1 {
            let parent = &lower[lower[0] as usize + 1..];
            if let Some(p) = self.find(parent) {
                return Some(p);
            }
        }
        Some(f)
    }

    /// Every concrete view (default and named) of every family, in no particular order.
    pub fn zones(&self) -> impl Iterator<Item = &Arc<Zone>> {
        self.by_id.values()
    }

    /// Every family.
    pub fn families(&self) -> impl Iterator<Item = &Family> {
        self.families.values()
    }

    /// Number of concrete views.
    pub fn view_count(&self) -> usize {
        self.by_id.len()
    }

    /// Approximate heap bytes of every view's record tree and journal plus every matcher; the
    /// figure the snapshot's memory budget is checked against.
    pub fn heap_bytes(&self) -> u64 {
        let zones: usize = self.by_id.values().map(|z| z.heap_bytes()).sum();
        let matchers: usize = self
            .families
            .values()
            .filter_map(|f| f.matcher.as_ref())
            .map(ViewMatcher::heap_bytes)
            .sum();
        (zones + matchers) as u64
    }

    /// Test helper: this set with the default view of zone `origin` having its UPDATE keys
    /// replaced by `keys`.
    #[cfg(test)]
    pub fn with_update_keys(mut self, origin: &str, keys: Vec<String>) -> AuthSet {
        use super::name::from_ascii;
        let wire: Box<[u8]> = from_ascii(origin).expect("origin").into();
        let family = self.families.get_mut(&wire).expect("zone in set");
        let mut z = (*family.default).clone();
        z.update_keys = keys
            .iter()
            .map(|k| {
                from_ascii(&k.to_ascii_lowercase())
                    .expect("key name")
                    .into()
            })
            .collect();
        let z = Arc::new(z);
        self.by_id.insert(z.ident.zone_id.clone(), z.clone());
        family.default = z;
        self
    }
}
