//! Split-horizon client-network matcher: maps a client address to a view index by the longest
//! matching prefix.
//!
//! One [`ViewMatcher`] serves one split family. Each address family has a disjoint, sorted range
//! table (`u32` for IPv4, `u128` for IPv6); a lookup is one binary search, with no allocation and
//! no lock. View index 0 is the default view; named views are 1..=31 in input order. Selection is
//! the longest (innermost) matching prefix; unmatched clients get 0. IPv4-mapped IPv6 clients use
//! the IPv4 table, as `acl.rs` does.
//!
//! The Go twin (`zone/viewmatch.go`) reads the same vectors from `testdata/viewmatch/vectors.json`.

use ipnet::{IpNet, Ipv4Net, Ipv6Net};
use std::collections::HashMap;
use std::net::IpAddr;

/// Named views per family, not counting the default view (32 views including default).
pub const MAX_NAMED_VIEWS: usize = 31;
/// CIDRs per named view.
pub const MAX_CIDRS_PER_VIEW: usize = 128;

#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
pub enum ViewMatchError {
    #[error("{0} named views exceed the limit of {MAX_NAMED_VIEWS} (32 including default)")]
    TooManyViews(usize),
    #[error("view {view} has {count} CIDRs, the limit is {MAX_CIDRS_PER_VIEW}")]
    TooManyCidrs { view: usize, count: usize },
    #[error("view {0} has no CIDRs; named views need at least one")]
    EmptyView(usize),
    #[error("invalid CIDR {cidr:?}: {reason}")]
    InvalidCidr { cidr: String, reason: String },
    #[error("IPv4-mapped IPv6 CIDR {0} is not allowed; use IPv4 notation")]
    MappedV6(String),
    #[error("prefix {prefix} is assigned to both view {first} and view {second}")]
    DuplicatePrefix {
        prefix: String,
        first: usize,
        second: usize,
    },
}

impl ViewMatchError {
    /// Stable identifier shared with the Go twin and `vectors.json`.
    pub fn kind(&self) -> &'static str {
        match self {
            Self::TooManyViews(_) => "too_many_views",
            Self::TooManyCidrs { .. } => "too_many_cidrs",
            Self::EmptyView(_) => "empty_view",
            Self::InvalidCidr { .. } => "invalid_cidr",
            Self::MappedV6(_) => "mapped_v6",
            Self::DuplicatePrefix { .. } => "duplicate_prefix",
        }
    }
}

/// Address types of the two tables.
trait Addr: Copy + Ord {
    const ZERO: Self;
    const MAX: Self;
    /// `self + 1`; only called when `self != MAX`.
    fn succ(self) -> Self;
}
impl Addr for u32 {
    const ZERO: u32 = 0;
    const MAX: u32 = u32::MAX;
    fn succ(self) -> u32 {
        self + 1
    }
}
impl Addr for u128 {
    const ZERO: u128 = 0;
    const MAX: u128 = u128::MAX;
    fn succ(self) -> u128 {
        self + 1
    }
}

/// Disjoint segments covering the whole address space: segment `i` starts at `starts[i]` and
/// runs to the next start. `starts[0] == 0`; adjacent segments never share a view.
#[derive(Debug, Clone, PartialEq, Eq)]
struct RangeTable<T> {
    starts: Box<[T]>,
    view: Box<[u8]>,
}

/// Sets the view from `start` on: replaces a segment already starting there, and merges with an
/// equal predecessor.
fn emit<T: Addr>(out: &mut Vec<(T, u8)>, start: T, view: u8) {
    if out.last().is_some_and(|l| l.0 == start) {
        out.last_mut().expect("checked non-empty").1 = view;
        let n = out.len();
        if n >= 2 && out[n - 2].1 == view {
            out.pop();
        }
    } else if out.last().is_none_or(|l| l.1 != view) {
        out.push((start, view));
    }
}

impl<T: Addr> RangeTable<T> {
    /// `prefixes` are inclusive `(start, end, view)` ranges; any two either nest or are disjoint.
    fn build(mut prefixes: Vec<(T, T, u8)>) -> Self {
        // Start ascending, then widest first, so an enclosing prefix precedes what it contains.
        prefixes.sort_unstable_by(|a, b| a.0.cmp(&b.0).then(b.1.cmp(&a.1)));
        let mut out: Vec<(T, u8)> = vec![(T::ZERO, 0)];
        let mut stack: Vec<(T, u8)> = Vec::new(); // (end, view) of the open prefixes
        for (s, e, v) in prefixes {
            while let Some(&(end, _)) = stack.last() {
                if end >= s {
                    break;
                }
                stack.pop();
                emit(&mut out, end.succ(), stack.last().map_or(0, |t| t.1));
            }
            emit(&mut out, s, v);
            stack.push((e, v));
        }
        while let Some((end, _)) = stack.pop() {
            if end == T::MAX {
                break; // every enclosing prefix also ends at the top
            }
            emit(&mut out, end.succ(), stack.last().map_or(0, |t| t.1));
        }
        RangeTable {
            starts: out.iter().map(|s| s.0).collect(),
            view: out.iter().map(|s| s.1).collect(),
        }
    }

    #[inline]
    fn select(&self, a: T) -> u8 {
        // starts[0] == 0 <= a, so the partition point is at least 1.
        self.view[self.starts.partition_point(|&s| s <= a) - 1]
    }

    fn segments(&self) -> usize {
        self.starts.len()
    }
}

/// Client address to view index for one split family.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ViewMatcher {
    v4: RangeTable<u32>,
    v6: RangeTable<u128>,
    named: usize,
}

impl ViewMatcher {
    /// Builds a matcher. `views[i]` holds the CIDRs of named view `i + 1` (view 0 is the default
    /// and has none). Host bits are masked (`10.1.2.3/8` is `10.0.0.0/8`) before equality is
    /// checked. The same prefix repeated inside one view is accepted; in two views it is an error.
    pub fn build(views: &[Vec<IpNet>]) -> Result<ViewMatcher, ViewMatchError> {
        if views.len() > MAX_NAMED_VIEWS {
            return Err(ViewMatchError::TooManyViews(views.len()));
        }
        let mut owner: HashMap<IpNet, usize> = HashMap::new();
        let mut v4 = Vec::new();
        let mut v6 = Vec::new();
        for (i, cidrs) in views.iter().enumerate() {
            let view = i + 1;
            if cidrs.is_empty() {
                return Err(ViewMatchError::EmptyView(view));
            }
            if cidrs.len() > MAX_CIDRS_PER_VIEW {
                return Err(ViewMatchError::TooManyCidrs {
                    view,
                    count: cidrs.len(),
                });
            }
            for net in cidrs {
                let net = net.trunc();
                if let IpNet::V6(n) = net
                    && n.prefix_len() >= 96
                    && n.network().to_ipv4_mapped().is_some()
                {
                    return Err(ViewMatchError::MappedV6(net.to_string()));
                }
                match owner.insert(net, view) {
                    Some(first) if first != view => {
                        return Err(ViewMatchError::DuplicatePrefix {
                            prefix: net.to_string(),
                            first,
                            second: view,
                        });
                    }
                    Some(_) => continue,
                    None => {}
                }
                // `view` <= 31 was checked above.
                let id = view as u8;
                match net {
                    IpNet::V4(n) => v4.push((u32::from(n.network()), u32::from(n.broadcast()), id)),
                    IpNet::V6(n) => {
                        v6.push((u128::from(n.network()), u128::from(n.broadcast()), id));
                    }
                }
            }
        }
        Ok(ViewMatcher {
            v4: RangeTable::build(v4),
            v6: RangeTable::build(v6),
            named: views.len(),
        })
    }

    /// Like [`build`](Self::build) from CIDR strings.
    pub fn build_from_strs<S: AsRef<str>>(views: &[Vec<S>]) -> Result<ViewMatcher, ViewMatchError> {
        let mut parsed = Vec::with_capacity(views.len());
        for cidrs in views {
            let mut nets = Vec::with_capacity(cidrs.len());
            for c in cidrs {
                let c = c.as_ref();
                nets.push(
                    c.parse::<IpNet>()
                        .map_err(|e| ViewMatchError::InvalidCidr {
                            cidr: c.to_string(),
                            reason: e.to_string(),
                        })?,
                );
            }
            parsed.push(nets);
        }
        Self::build(&parsed)
    }

    /// The view index for a client: 0 (default) or 1..=31. Allocation-free, lock-free,
    /// O(log n).
    #[inline]
    pub fn select(&self, ip: IpAddr) -> u8 {
        match ip {
            IpAddr::V4(a) => self.v4.select(u32::from(a)),
            IpAddr::V6(a) => match a.to_ipv4_mapped() {
                Some(v4) => self.v4.select(u32::from(v4)),
                None => self.v6.select(u128::from(a)),
            },
        }
    }

    /// Number of named views (excluding default).
    pub fn named_views(&self) -> usize {
        self.named
    }

    /// Range-table segments, IPv4 and IPv6 (for memory budgets and tests).
    pub fn segments(&self) -> (usize, usize) {
        (self.v4.segments(), self.v6.segments())
    }

    /// Approximate heap bytes of both tables.
    pub fn heap_bytes(&self) -> usize {
        self.v4.segments() * (size_of::<u32>() + 1) + self.v6.segments() * (size_of::<u128>() + 1)
    }
}

/// Convenience for tests and the benchmark: a masked IPv4 prefix.
pub fn v4_net(addr: u32, len: u8) -> IpNet {
    IpNet::V4(
        Ipv4Net::new(addr.into(), len)
            .expect("prefix length <= 32")
            .trunc(),
    )
}

/// Convenience for tests and the benchmark: a masked IPv6 prefix.
pub fn v6_net(addr: u128, len: u8) -> IpNet {
    IpNet::V6(
        Ipv6Net::new(addr.into(), len)
            .expect("prefix length <= 128")
            .trunc(),
    )
}

#[cfg(test)]
mod tests {
    use super::*;

    fn m(views: &[&[&str]]) -> ViewMatcher {
        let v: Vec<Vec<&str>> = views.iter().map(|v| v.to_vec()).collect();
        ViewMatcher::build_from_strs(&v).unwrap()
    }
    fn sel(m: &ViewMatcher, ip: &str) -> u8 {
        m.select(ip.parse().unwrap())
    }

    #[test]
    fn default_only_and_unmatched() {
        let d = ViewMatcher::build(&[]).unwrap();
        assert_eq!(d.segments(), (1, 1));
        assert_eq!(sel(&d, "1.2.3.4"), 0);
        assert_eq!(sel(&d, "2001:db8::1"), 0);
        let v = m(&[&["10.0.0.0/8"]]);
        assert_eq!(sel(&v, "11.0.0.0"), 0);
        assert_eq!(sel(&v, "::1"), 0);
    }

    #[test]
    fn longest_prefix_wins_nested_and_overlapping() {
        // view 1: wide, and again inside view 3 (re-entering an outer view); view 2 nests in
        // view 1; view 3 nests in view 2.
        let v = m(&[
            &["10.0.0.0/8", "10.1.2.128/25"],
            &["10.1.0.0/16"],
            &["10.1.2.0/24"],
        ]);
        assert_eq!(sel(&v, "10.0.0.1"), 1);
        assert_eq!(sel(&v, "10.1.0.1"), 2);
        assert_eq!(sel(&v, "10.1.2.1"), 3);
        assert_eq!(sel(&v, "10.1.2.127"), 3);
        assert_eq!(sel(&v, "10.1.2.128"), 1);
        assert_eq!(sel(&v, "10.1.2.255"), 1);
        assert_eq!(sel(&v, "10.1.3.0"), 2);
        assert_eq!(sel(&v, "10.2.0.0"), 1);
        assert_eq!(sel(&v, "11.0.0.0"), 0);
    }

    #[test]
    fn boundaries_of_every_range() {
        let v = m(&[
            &["10.0.0.0/8"],
            &["10.0.0.0/16", "10.255.0.0/16"],
            &["192.0.2.0/24"],
        ]);
        let cases = [
            ("9.255.255.255", 0),
            ("10.0.0.0", 2),
            ("10.0.255.255", 2),
            ("10.1.0.0", 1),
            ("10.254.255.255", 1),
            ("10.255.0.0", 2),
            ("10.255.255.255", 2),
            ("11.0.0.0", 0),
            ("192.0.1.255", 0),
            ("192.0.2.0", 3),
            ("192.0.2.255", 3),
            ("192.0.3.0", 0),
        ];
        for (ip, want) in cases {
            assert_eq!(sel(&v, ip), want, "{ip}");
        }
        let v6 = m(&[&["2001:db8::/32"], &["2001:db8:1::/48"]]);
        let cases = [
            ("2001:db7:ffff:ffff:ffff:ffff:ffff:ffff", 0),
            ("2001:db8::", 1),
            ("2001:db8:0:ffff:ffff:ffff:ffff:ffff", 1),
            ("2001:db8:1::", 2),
            ("2001:db8:1:ffff:ffff:ffff:ffff:ffff", 2),
            ("2001:db8:2::", 1),
            ("2001:db8:ffff:ffff:ffff:ffff:ffff:ffff", 1),
            ("2001:db9::", 0),
        ];
        for (ip, want) in cases {
            assert_eq!(sel(&v6, ip), want, "{ip}");
        }
    }

    #[test]
    fn extremes_of_the_address_space() {
        let v = m(&[&[
            "0.0.0.0/32",
            "255.255.255.255/32",
            "::/128",
            "ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff/128",
        ]]);
        assert_eq!(sel(&v, "0.0.0.0"), 1);
        assert_eq!(sel(&v, "0.0.0.1"), 0);
        assert_eq!(sel(&v, "255.255.255.254"), 0);
        assert_eq!(sel(&v, "255.255.255.255"), 1);
        assert_eq!(sel(&v, "::"), 1);
        assert_eq!(sel(&v, "::1"), 0);
        assert_eq!(sel(&v, "ffff:ffff:ffff:ffff:ffff:ffff:ffff:fffe"), 0);
        assert_eq!(sel(&v, "ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff"), 1);
    }

    #[test]
    fn explicit_slash_zero_and_nested_in_it() {
        let v = m(&[&["0.0.0.0/0", "::/0"], &["10.0.0.0/8", "2001:db8::/32"]]);
        assert_eq!(sel(&v, "1.1.1.1"), 1);
        assert_eq!(sel(&v, "10.9.9.9"), 2);
        assert_eq!(sel(&v, "255.255.255.255"), 1);
        assert_eq!(sel(&v, "2001:db8::1"), 2);
        assert_eq!(sel(&v, "fe80::1"), 1);
        // Mapped clients use the IPv4 table, not ::/0.
        assert_eq!(sel(&v, "::ffff:10.1.1.1"), 2);
        assert_eq!(sel(&v, "::ffff:1.1.1.1"), 1);
        // View 1 around view 2's /8: three segments.
        assert_eq!(v.segments().0, 3);
    }

    #[test]
    fn mapped_ipv4_clients_use_the_ipv4_table() {
        let v = m(&[&["192.0.2.0/24"], &["2001:db8::/32"]]);
        assert_eq!(sel(&v, "::ffff:192.0.2.9"), 1);
        assert_eq!(sel(&v, "::ffff:192.0.3.9"), 0);
        // Not mapped: the IPv4-compatible ::192.0.2.9 is an ordinary IPv6 address.
        assert_eq!(sel(&v, "::c000:209"), 0);
    }

    #[test]
    fn adjacent_equal_segments_merge() {
        let v = m(&[&["10.0.0.0/9", "10.128.0.0/9"]]);
        assert_eq!(v.segments().0, 3);
        assert_eq!(sel(&v, "10.127.255.255"), 1);
        assert_eq!(sel(&v, "10.128.0.0"), 1);
        // A nested prefix of the same view disappears into its parent.
        let v = m(&[&["10.0.0.0/8", "10.1.0.0/16"]]);
        assert_eq!(v.segments().0, 3);
    }

    #[test]
    fn host_bits_are_masked_and_equal_after_masking() {
        let v = m(&[&["10.1.2.3/8"]]);
        assert_eq!(sel(&v, "10.200.0.0"), 1);
        assert_eq!(sel(&v, "9.255.255.255"), 0);
        let e =
            ViewMatcher::build_from_strs(&[vec!["10.0.0.0/8"], vec!["10.9.9.9/8"]]).unwrap_err();
        assert_eq!(e.kind(), "duplicate_prefix");
        // The same prefix twice in one view is harmless.
        assert!(ViewMatcher::build_from_strs(&[vec!["10.0.0.0/8", "10.1.1.1/8"]]).is_ok());
    }

    #[test]
    fn validation_errors() {
        let kind = |v: Vec<Vec<&str>>| ViewMatcher::build_from_strs(&v).unwrap_err().kind();
        assert_eq!(kind(vec![vec!["::ffff:10.0.0.0/104"]]), "mapped_v6");
        assert_eq!(kind(vec![vec!["::ffff:0:0/96"]]), "mapped_v6");
        assert_eq!(kind(vec![vec!["::ffff:10.1.2.3/128"]]), "mapped_v6");
        assert_eq!(kind(vec![vec!["10.0.0.0/8"], vec![]]), "empty_view");
        assert_eq!(kind(vec![vec!["nonsense"]]), "invalid_cidr");
        assert_eq!(kind(vec![vec!["10.0.0.0/33"]]), "invalid_cidr");
        assert_eq!(
            kind(vec![vec!["2001:db8::/32"], vec!["2001:db8::1/32"]]),
            "duplicate_prefix"
        );
        // Prefixes wider than the mapped block are fine.
        assert!(ViewMatcher::build_from_strs(&[vec!["::/0", "::/95"]]).is_ok());
    }

    #[test]
    fn limits() {
        let ok: Vec<Vec<IpNet>> = (0..31).map(|i| vec![v4_net(i << 24, 8)]).collect();
        let mm = ViewMatcher::build(&ok).unwrap();
        assert_eq!(mm.named_views(), 31);
        assert_eq!(mm.select("30.0.0.1".parse().unwrap()), 31);
        let over: Vec<Vec<IpNet>> = (0..32).map(|i| vec![v4_net(i << 24, 8)]).collect();
        assert_eq!(
            ViewMatcher::build(&over).unwrap_err(),
            ViewMatchError::TooManyViews(32)
        );
        let c128: Vec<IpNet> = (0..128).map(|i| v4_net(i << 16, 16)).collect();
        assert!(ViewMatcher::build(&[c128]).is_ok());
        let c129: Vec<IpNet> = (0..129).map(|i| v4_net(i << 16, 16)).collect();
        assert_eq!(
            ViewMatcher::build(&[c129]).unwrap_err(),
            ViewMatchError::TooManyCidrs {
                view: 1,
                count: 129
            }
        );
        // The 128 counts every CIDR of the view, both families together.
        let mixed: Vec<IpNet> = (0..65)
            .map(|i| v4_net(i << 16, 16))
            .chain((0..64).map(|i| v6_net(i << 100, 28)))
            .collect();
        assert_eq!(mixed.len(), 129);
        assert!(ViewMatcher::build(&[mixed]).is_err());
    }
}
