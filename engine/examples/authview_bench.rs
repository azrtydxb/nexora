//! Split-DNS view selection benchmark: median ns per selection over several interleaved rounds.
//!   authview_bench --json authview.json
//! Configurations: `default_only` (no matcher, the cost of the `Option` test), `views_2`, and
//! `views_32x128` for IPv4 and IPv6 separately (31 named views of 128 nested and overlapping
//! CIDRs, plus the default view). Clients are a mix of random addresses and "worst-depth"
//! addresses taken from the deepest prefix chains. Every config selects over the same number of
//! clients through the same `Option<&ViewMatcher>` code path.
//! This measures selection alone. The end-to-end ratio (`find_for_query + select + respond`)
//! needs the dispatch wiring and is pending that unit.
use clap::Parser;
use ipnet::IpNet;
use nexora_engine::authoritative::viewmatch::{
    MAX_CIDRS_PER_VIEW, MAX_NAMED_VIEWS, ViewMatcher, v4_net, v6_net,
};
use std::collections::HashSet;
use std::net::IpAddr;
use std::path::PathBuf;
use std::time::Instant;

#[derive(Parser)]
struct Args {
    #[arg(long, default_value_t = 9)]
    rounds: usize,
    /// Clients per round.
    #[arg(long, default_value_t = 1 << 20)]
    clients: usize,
    #[arg(long, default_value_t = 1)]
    seed: u64,
    /// Share of clients drawn from the deepest prefix chains.
    #[arg(long, default_value_t = 0.5)]
    deep_share: f64,
    #[arg(long)]
    json: Option<PathBuf>,
}

struct Rng(u64);
impl Rng {
    fn next(&mut self) -> u64 {
        self.0 ^= self.0 << 13;
        self.0 ^= self.0 >> 7;
        self.0 ^= self.0 << 17;
        self.0
    }
    fn below(&mut self, n: usize) -> usize {
        (self.next() % n as u64) as usize
    }
    fn u128(&mut self) -> u128 {
        (u128::from(self.next()) << 64) | u128::from(self.next())
    }
}

struct Config {
    name: String,
    matcher: Option<ViewMatcher>,
    clients: Vec<IpAddr>,
}

/// `nviews` named views of up to `per` CIDRs each, built from chains of nested prefixes of one
/// address (so lookups really see depth), spread randomly over the views. Returns the views and
/// the addresses of the deepest chains.
fn build_set(
    r: &mut Rng,
    v6: bool,
    nviews: usize,
    per: usize,
) -> (Vec<Vec<IpNet>>, Vec<(usize, IpAddr)>) {
    let mut views: Vec<Vec<IpNet>> = vec![Vec::new(); nviews];
    let mut seen: HashSet<IpNet> = HashSet::new();
    let mut deep: Vec<(usize, IpAddr)> = Vec::new();
    let mut guard = 0;
    while views.iter().any(|v| v.len() < per) && guard < 1_000_000 {
        guard += 1;
        let addr = r.u128();
        // Chain of 1..=12 nested prefixes with growing length.
        let (min_len, max_len, step) = if v6 { (8, 128, 12) } else { (4, 32, 3) };
        let mut len = min_len + r.below(8);
        let depth = 1 + r.below(12);
        let mut made = 0;
        for _ in 0..depth {
            if len > max_len {
                break;
            }
            let vi = r.below(nviews);
            let net = if v6 {
                v6_net(addr, len as u8)
            } else {
                v4_net((addr >> 96) as u32, len as u8)
            };
            if views[vi].len() < per && seen.insert(net) {
                views[vi].push(net);
                made += 1;
            }
            len += 1 + r.below(step);
        }
        let a = if v6 {
            IpAddr::from(addr.to_be_bytes())
        } else {
            IpAddr::from(((addr >> 96) as u32).to_be_bytes())
        };
        deep.push((made, a));
    }
    deep.sort_by_key(|d| std::cmp::Reverse(d.0));
    deep.truncate(256);
    (views, deep)
}

fn clients(
    r: &mut Rng,
    v6: bool,
    n: usize,
    deep_share: f64,
    deep: &[(usize, IpAddr)],
) -> Vec<IpAddr> {
    (0..n)
        .map(|_| {
            if !deep.is_empty() && (r.next() >> 11) as f64 / (1u64 << 53) as f64 <= deep_share {
                deep[r.below(deep.len())].1
            } else if v6 {
                IpAddr::from(r.u128().to_be_bytes())
            } else {
                IpAddr::from(((r.u128() >> 96) as u32).to_be_bytes())
            }
        })
        .collect()
}

/// One pass: select for every client; returns ns per selection. Both the optional matcher and
/// the clients go through `black_box`, so the default-only loop cannot be folded away.
fn time_pass(m: &Option<ViewMatcher>, clients: &[IpAddr]) -> (f64, u64) {
    let m = std::hint::black_box(m).as_ref();
    let t = Instant::now();
    let mut sum = 0u64;
    for &c in clients {
        // The per-client black_box keeps the default-only loop from folding to a constant.
        let v = match m {
            Some(m) => m.select(std::hint::black_box(c)),
            None => std::hint::black_box(c).is_ipv4().into(),
        };
        sum += u64::from(std::hint::black_box(v));
    }
    let ns = t.elapsed().as_nanos() as f64 / clients.len().max(1) as f64;
    (ns, std::hint::black_box(sum))
}

fn median(mut v: Vec<f64>) -> f64 {
    v.sort_by(f64::total_cmp);
    v[v.len() / 2]
}

#[derive(serde::Serialize)]
struct Row {
    name: String,
    views: usize,
    cidrs: usize,
    segments_v4: usize,
    segments_v6: usize,
    heap_bytes: usize,
    median_ns: f64,
    min_ns: f64,
    max_ns: f64,
    nonzero_share: f64,
}

#[derive(serde::Serialize)]
struct Report {
    rounds: usize,
    clients: usize,
    deep_share: f64,
    rows: Vec<Row>,
    ratio_v4_32x128_over_default_only: f64,
    ratio_v6_32x128_over_default_only: f64,
    end_to_end: &'static str,
}

fn main() {
    let a = Args::parse();
    let mut r = Rng(a.seed.max(1));
    let mut cfgs: Vec<Config> = Vec::new();

    // Default-only: no matcher; clients are the IPv4 mix so they are comparable.
    let (v4_big, v4_deep) = build_set(&mut r, false, MAX_NAMED_VIEWS, MAX_CIDRS_PER_VIEW);
    let (v6_big, v6_deep) = build_set(&mut r, true, MAX_NAMED_VIEWS, MAX_CIDRS_PER_VIEW);
    let c4 = clients(&mut r, false, a.clients, a.deep_share, &v4_deep);
    let c6 = clients(&mut r, true, a.clients, a.deep_share, &v6_deep);
    cfgs.push(Config {
        name: "default_only_v4".into(),
        matcher: None,
        clients: c4.clone(),
    });
    cfgs.push(Config {
        name: "default_only_v6".into(),
        matcher: None,
        clients: c6.clone(),
    });
    let two_v4 = vec![
        vec![v4_net(10 << 24, 8)],
        vec![v4_net(172 << 24 | 16 << 16, 12)],
    ];
    cfgs.push(Config {
        name: "views_2_v4".into(),
        matcher: Some(ViewMatcher::build(&two_v4).unwrap()),
        clients: c4.clone(),
    });
    let two_v6 = vec![
        vec![v6_net(0x2001_0db8u128 << 96, 32)],
        vec![v6_net(0xfd00u128 << 112, 8)],
    ];
    cfgs.push(Config {
        name: "views_2_v6".into(),
        matcher: Some(ViewMatcher::build(&two_v6).unwrap()),
        clients: c6.clone(),
    });
    cfgs.push(Config {
        name: "views_32x128_v4".into(),
        matcher: Some(ViewMatcher::build(&v4_big).unwrap()),
        clients: c4,
    });
    cfgs.push(Config {
        name: "views_32x128_v6".into(),
        matcher: Some(ViewMatcher::build(&v6_big).unwrap()),
        clients: c6,
    });

    // Warm up, then interleave the configs round by round.
    for c in &cfgs {
        time_pass(&c.matcher, &c.clients);
    }
    let mut samples: Vec<Vec<f64>> = vec![Vec::new(); cfgs.len()];
    for _ in 0..a.rounds {
        for (i, c) in cfgs.iter().enumerate() {
            samples[i].push(time_pass(&c.matcher, &c.clients).0);
        }
    }

    let rows: Vec<Row> = cfgs
        .iter()
        .zip(&samples)
        .map(|(c, s)| {
            let (v4, v6) = c.matcher.as_ref().map_or((1, 1), ViewMatcher::segments);
            let nonzero = c.matcher.as_ref().map_or(0.0, |m| {
                c.clients.iter().filter(|&&ip| m.select(ip) != 0).count() as f64
                    / c.clients.len() as f64
            });
            let views = c.matcher.as_ref().map_or(0, ViewMatcher::named_views);
            Row {
                name: c.name.clone(),
                views: views + 1,
                cidrs: if c.name.contains("32x128") {
                    let set = if c.name.ends_with("v4") {
                        &v4_big
                    } else {
                        &v6_big
                    };
                    set.iter().map(Vec::len).sum()
                } else {
                    views
                },
                segments_v4: v4,
                segments_v6: v6,
                heap_bytes: c.matcher.as_ref().map_or(0, ViewMatcher::heap_bytes),
                median_ns: median(s.clone()),
                min_ns: s.iter().copied().fold(f64::MAX, f64::min),
                max_ns: s.iter().copied().fold(0.0, f64::max),
                nonzero_share: nonzero,
            }
        })
        .collect();
    let ns = |name: &str| rows.iter().find(|r| r.name == name).unwrap().median_ns;
    let report = Report {
        rounds: a.rounds,
        clients: a.clients,
        deep_share: a.deep_share,
        ratio_v4_32x128_over_default_only: ns("views_32x128_v4") / ns("default_only_v4"),
        ratio_v6_32x128_over_default_only: ns("views_32x128_v6") / ns("default_only_v6"),
        rows,
        end_to_end: "pending: find_for_query + select + respond needs the dispatch wiring",
    };
    let json = serde_json::to_string_pretty(&report).unwrap();
    println!("{json}");
    for row in &report.rows {
        eprintln!("{:<18} {:>8.2} ns/selection", row.name, row.median_ns);
    }
    eprintln!(
        "ratio 32x128 / default-only: v4 {:.2}  v6 {:.2} (selection alone; absolute ns above)",
        report.ratio_v4_32x128_over_default_only, report.ratio_v6_32x128_over_default_only
    );
    if let Some(p) = a.json {
        std::fs::write(p, json).unwrap();
    }
}
