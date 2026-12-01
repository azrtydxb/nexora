//! Split-DNS view matcher: the shared vectors and a seeded property test against a brute-force
//! longest-prefix oracle (the repository has no proptest).

use ipnet::IpNet;
use nexora_engine::authoritative::viewmatch::{
    MAX_CIDRS_PER_VIEW, MAX_NAMED_VIEWS, ViewMatcher, v4_net, v6_net,
};
use std::net::IpAddr;

fn vectors() -> serde_json::Value {
    let p = concat!(
        env!("CARGO_MANIFEST_DIR"),
        "/../testdata/viewmatch/vectors.json"
    );
    serde_json::from_str(&std::fs::read_to_string(p).expect("read vectors.json"))
        .expect("parse vectors.json")
}

fn views_of(v: &serde_json::Value) -> Vec<Vec<String>> {
    v.as_array()
        .unwrap()
        .iter()
        .map(|c| {
            c.as_array()
                .unwrap()
                .iter()
                .map(|s| s.as_str().unwrap().to_string())
                .collect()
        })
        .collect()
}

#[test]
fn shared_vectors_select() {
    let doc = vectors();
    let mut checked = 0;
    for case in doc["cases"].as_array().unwrap() {
        let name = case["name"].as_str().unwrap();
        let m = ViewMatcher::build_from_strs(&views_of(&case["views"]))
            .unwrap_or_else(|e| panic!("{name}: {e}"));
        for q in case["queries"].as_array().unwrap() {
            let ip: IpAddr = q["ip"].as_str().unwrap().parse().unwrap();
            let want = q["view"].as_u64().unwrap() as u8;
            assert_eq!(m.select(ip), want, "{name}: {ip}");
            checked += 1;
        }
    }
    assert!(checked > 300, "vectors look truncated: {checked}");
}

#[test]
fn shared_vectors_errors() {
    let doc = vectors();
    for case in doc["errors"].as_array().unwrap() {
        let name = case["name"].as_str().unwrap();
        let err = ViewMatcher::build_from_strs(&views_of(&case["views"]))
            .expect_err(name)
            .kind();
        assert_eq!(err, case["error"].as_str().unwrap(), "{name}");
    }
}

struct Rng(u64);
impl Rng {
    fn next(&mut self) -> u64 {
        // xorshift64*
        self.0 ^= self.0 >> 12;
        self.0 ^= self.0 << 25;
        self.0 ^= self.0 >> 27;
        self.0.wrapping_mul(0x2545_F491_4F6C_DD1D)
    }
    fn below(&mut self, n: usize) -> usize {
        (self.next() % n as u64) as usize
    }
    fn u128(&mut self) -> u128 {
        (u128::from(self.next()) << 64) | u128::from(self.next())
    }
}

/// Brute force: the longest prefix of any view containing `ip`, else 0.
fn oracle(views: &[Vec<IpNet>], ip: IpAddr) -> u8 {
    let ip = match ip {
        IpAddr::V6(a) => a.to_ipv4_mapped().map_or(IpAddr::V6(a), IpAddr::V4),
        v4 => v4,
    };
    let mut best = (0u8, -1i32);
    for (i, v) in views.iter().enumerate() {
        for n in v {
            if n.contains(&ip) && i32::from(n.prefix_len()) > best.1 {
                best = (i as u8 + 1, i32::from(n.prefix_len()));
            }
        }
    }
    best.0
}

/// Random nested/overlapping prefix sets: chains of one address at increasing lengths, spread
/// over views without repeating a canonical prefix. Returns the sets and some deep addresses.
fn random_set(r: &mut Rng, nviews: usize, per: usize) -> (Vec<Vec<IpNet>>, Vec<IpAddr>) {
    let mut views: Vec<Vec<IpNet>> = vec![Vec::new(); nviews];
    let mut seen = std::collections::HashSet::new();
    let mut deep = Vec::new();
    let mut guard = 0;
    while views.iter().any(|v| v.len() < per) && guard < 100_000 {
        guard += 1;
        let v4 = r.below(2) == 0;
        let a = r.u128();
        let (lo, hi) = if v4 { (0u8, 32u8) } else { (0, 128) };
        // Cluster addresses so chains and neighbours collide.
        let a = if v4 {
            a >> 96 & 0x0f0f_ffff
        } else {
            a & !(0xffff_u128 << 112) | 1 << 125
        };
        let depth = 1 + r.below(5);
        let mut len = lo + r.below(8) as u8;
        for _ in 0..depth {
            let vi = r.below(nviews);
            let net = if v4 {
                v4_net(a as u32, len.min(hi))
            } else {
                v6_net(a, len.min(hi))
            };
            if views[vi].len() < per && seen.insert(net) {
                views[vi].push(net);
            }
            len = len
                .saturating_add(1 + r.below(if v4 { 8 } else { 24 }) as u8)
                .min(hi);
        }
        deep.push(if v4 {
            IpAddr::from((a as u32).to_be_bytes())
        } else {
            IpAddr::from(a.to_be_bytes())
        });
    }
    (views, deep)
}

fn probes(r: &mut Rng, views: &[Vec<IpNet>], deep: &[IpAddr]) -> Vec<IpAddr> {
    // Keep the brute-force oracle affordable on the largest sets: about 300 prefixes probed.
    let total: usize = views.iter().map(Vec::len).sum();
    let step = (total / 300).max(1);
    let mut out: Vec<IpAddr> = deep.iter().copied().step_by(step).collect();
    for v in views {
        for n in v.iter().step_by(step) {
            // First and last address and their neighbours.
            let (lo, hi) = match n {
                IpNet::V4(n) => (
                    u128::from(u32::from(n.network())),
                    u128::from(u32::from(n.broadcast())),
                ),
                IpNet::V6(n) => (u128::from(n.network()), u128::from(n.broadcast())),
            };
            let max = if n.addr().is_ipv4() {
                u128::from(u32::MAX)
            } else {
                u128::MAX
            };
            let mk = |x: u128| {
                if n.addr().is_ipv4() {
                    IpAddr::from((x as u32).to_be_bytes())
                } else {
                    IpAddr::from(x.to_be_bytes())
                }
            };
            for x in [lo, hi, lo.wrapping_sub(1) & max, hi.wrapping_add(1) & max] {
                out.push(mk(x));
            }
        }
    }
    for _ in 0..100 {
        out.push(IpAddr::from(((r.u128() >> 96) as u32).to_be_bytes()));
        out.push(IpAddr::from(r.u128().to_be_bytes()));
        // Mapped IPv4 clients.
        out.push(IpAddr::V6(
            std::net::Ipv4Addr::from((r.u128() >> 96) as u32).to_ipv6_mapped(),
        ));
    }
    out
}

#[test]
fn matches_brute_force_oracle_on_random_sets() {
    let mut r = Rng(0x9E37_79B9_7F4A_7C15);
    let shapes = [
        (1, 1),
        (2, 4),
        (5, 16),
        (31, 8),
        (31, 128),
        (31, 128),
        (12, 128),
    ];
    for round in 0..28 {
        let (nv, per) = shapes[round % shapes.len()];
        let (views, deep) = random_set(&mut r, nv, per);
        let m = ViewMatcher::build(&views).unwrap();
        for ip in probes(&mut r, &views, &deep) {
            assert_eq!(m.select(ip), oracle(&views, ip), "round {round} {ip}");
        }
    }
}

#[test]
fn full_size_limits_build() {
    let mut r = Rng(7);
    let (views, _) = random_set(&mut r, MAX_NAMED_VIEWS, MAX_CIDRS_PER_VIEW);
    assert_eq!(views.len(), 31);
    assert!(views.iter().all(|v| v.len() == 128));
    let m = ViewMatcher::build(&views).unwrap();
    let (a, b) = m.segments();
    assert!(a <= 2 * 3968 + 1 && b <= 2 * 3968 + 1);
}
