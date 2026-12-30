//! DNS rebinding protection: which addresses an answer from outside may not hold.
//!
//! A web site that answers its own name with an address inside the client's network turns the
//! client's browser into a way in. Only answers of the global upstreams and of recursion are
//! checked, by the name the client asked for: a CNAME to an allowed name does not help the site.

use crate::proto;
use hickory_proto::rr::rdata::svcb::SvcParamValue;
use hickory_proto::rr::{Name, RData, Record};
use hickory_proto::serialize::binary::BinEncodable;
use rustc_hash::FxHashSet;
use std::net::{IpAddr, Ipv4Addr, Ipv6Addr};

#[derive(Debug, Default)]
pub struct RebindGuard {
    /// Uncompressed lowercase wire names.
    allow: FxHashSet<Box<[u8]>>,
}

impl RebindGuard {
    pub fn build(c: &proto::RebindProtection) -> Result<Self, String> {
        let mut allow = FxHashSet::default();
        for (i, d) in c.allow_domains.iter().enumerate() {
            let invalid = |e| format!("rebind_protection.allow_domains[{i}]: {e}");
            let name = Name::from_ascii(d).map_err(invalid)?.to_lowercase();
            allow.insert(name.to_bytes().map_err(invalid)?.into_boxed_slice());
        }
        Ok(RebindGuard { allow })
    }

    /// Whether the name is at or below an allowed domain.
    pub fn allows(&self, qname_wire_lower: &[u8]) -> bool {
        let mut rest = qname_wire_lower;
        while !self.allow.is_empty() {
            if self.allow.contains(rest) {
                return true;
            }
            let len = usize::from(rest.first().copied().unwrap_or(0));
            match rest.get(1 + len..) {
                Some(next) if len != 0 => rest = next,
                _ => break,
            }
        }
        false
    }

    /// Whether the record leads a client to an internal address.
    pub fn refuses(r: &Record) -> bool {
        let hints = |params: &[(_, SvcParamValue)]| {
            params.iter().any(|(_, v)| match v {
                SvcParamValue::Ipv4Hint(h) => h.0.iter().any(|a| internal_v4(a.0)),
                SvcParamValue::Ipv6Hint(h) => h.0.iter().any(|a| internal_v6(a.0)),
                _ => false,
            })
        };
        match &r.data {
            RData::A(a) => internal(IpAddr::V4(a.0)),
            RData::AAAA(a) => internal(IpAddr::V6(a.0)),
            RData::HTTPS(h) => hints(&h.0.svc_params),
            RData::SVCB(s) => hints(&s.svc_params),
            _ => false,
        }
    }
}

fn internal(ip: IpAddr) -> bool {
    match ip {
        IpAddr::V4(a) => internal_v4(a),
        IpAddr::V6(a) => internal_v6(a),
    }
}

/// "This network" (reaches the host itself), private, shared (CGNAT), loopback and link-local.
fn internal_v4(a: Ipv4Addr) -> bool {
    let [first, second, ..] = a.octets();
    first == 0
        || a.is_private()
        || a.is_loopback()
        || a.is_link_local()
        || (first == 100 && second & 0xc0 == 64)
}

/// Unspecified, loopback, unique local, link-local, and internal IPv4 addresses inside the
/// IPv4-mapped and NAT64 (64:ff9b::/96) forms.
fn internal_v6(a: Ipv6Addr) -> bool {
    let s = a.segments();
    let embedded = || internal_v4(Ipv4Addr::from(((s[6] as u32) << 16) | s[7] as u32));
    a.is_unspecified()
        || a.is_loopback()
        || a.is_unique_local()
        || a.is_unicast_link_local()
        || (s[..6] == [0, 0, 0, 0, 0, 0xffff] && embedded())
        || (s[..6] == [0x64, 0xff9b, 0, 0, 0, 0] && embedded())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn internal_ranges() {
        for ip in [
            "0.0.0.0",
            "10.1.2.3",
            "100.64.0.1",
            "100.127.255.255",
            "127.0.0.2",
            "169.254.169.254",
            "172.16.0.1",
            "172.31.255.255",
            "192.168.1.1",
            "::",
            "::1",
            "fd00::1",
            "fe80::1",
            "::ffff:192.168.1.1",
            "64:ff9b::10.0.0.1",
        ] {
            assert!(internal(ip.parse().unwrap()), "{ip} is internal");
        }
        for ip in [
            "1.1.1.1",
            "100.63.255.255",
            "100.128.0.1",
            "172.32.0.1",
            "192.0.0.170",
            "2606:4700::1111",
            "::ffff:1.1.1.1",
            "64:ff9b::1.1.1.1",
        ] {
            assert!(!internal(ip.parse().unwrap()), "{ip} is public");
        }
    }

    #[test]
    fn allows_names_at_and_below_a_domain() {
        let g = RebindGuard::build(&proto::RebindProtection {
            allow_domains: vec!["Plex.Direct.".into()],
        })
        .unwrap();
        let allows = |n: &str| g.allows(&Name::from_ascii(n).unwrap().to_bytes().unwrap());
        assert!(allows("plex.direct.") && allows("a.b.plex.direct."));
        assert!(!allows("direct.") && !allows("xplex.direct.") && !allows("."));
        assert!(!RebindGuard::default().allows(&[0]));
    }
}
