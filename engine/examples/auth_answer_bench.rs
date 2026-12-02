//! Split-DNS end-to-end authoritative answer benchmark: median ns per hosted `A` query for
//!   auth_answer_bench [--rounds N] [--queries N] [--json out.json]
//! in three configurations, interleaved round by round:
//! - `default_only`: one default view, no matcher (the baseline);
//! - `views_2`: default plus two named views;
//! - `views_32x128`: default plus 31 named views holding 128 nested/overlapping CIDRs each.
//!
//! Each query does what `dispatch::fast` does after parsing: `find_for_query`, select the view
//! for the client, the allow-query check, and `respond_in` (lowercase, lookup, encode). Clients
//! are a mix of random addresses and addresses taken from the deepest prefix chains.
use ipnet::IpNet;
use nexora_engine::acl::Acl;
use nexora_engine::authoritative::answer::{Limits, Served, respond_in};
use nexora_engine::authoritative::msg::Question;
use nexora_engine::authoritative::name::{from_ascii, lowercase_into};
use nexora_engine::authoritative::nzf;
use nexora_engine::authoritative::set::AuthSet;
use nexora_engine::authoritative::viewmatch::v4_net;
use nexora_engine::authoritative::zone::{ViewIdent, Zone};
use std::collections::HashSet;
use std::net::IpAddr;
use std::sync::Arc;
use std::time::Instant;

const T_A: u16 = 1;
const T_NS: u16 = 2;
const T_SOA: u16 = 6;
const ORIGIN: &str = "example.test.";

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
}

fn image(tag: u8) -> Vec<u8> {
    let w = |s: &str| from_ascii(s).unwrap();
    let mut soa = w("ns1.example.test.");
    soa.extend_from_slice(&w("hostmaster.example.test."));
    for v in [1u32, 7200, 3600, 1209600, 300] {
        soa.extend_from_slice(&v.to_be_bytes());
    }
    let recs: Vec<(&str, u16, Vec<u8>)> = vec![
        (ORIGIN, T_SOA, soa),
        (ORIGIN, T_NS, w("ns1.example.test.")),
        ("ns1.example.test.", T_A, vec![192, 0, 2, 53]),
        ("www.example.test.", T_A, vec![10, 0, 0, tag]),
        ("www.example.test.", T_A, vec![10, 0, 1, tag]),
    ];
    let mut out = b"NZF1".to_vec();
    let o = w(ORIGIN);
    out.extend_from_slice(&[1, 0, o.len() as u8]);
    out.extend_from_slice(&o);
    for v in [1u32, 0, recs.len() as u32, 0] {
        out.extend_from_slice(&v.to_be_bytes());
    }
    for (owner, t, rdata) in &recs {
        let ow = w(owner);
        out.push(ow.len() as u8);
        out.extend_from_slice(&ow);
        out.extend_from_slice(&t.to_be_bytes());
        out.extend_from_slice(&1u16.to_be_bytes());
        out.extend_from_slice(&300u32.to_be_bytes());
        out.extend_from_slice(&(rdata.len() as u16).to_be_bytes());
        out.extend_from_slice(rdata);
    }
    out
}

fn view(name: &str, cidrs: &[IpNet], tag: u8) -> Arc<Zone> {
    let img = image(tag);
    let mut z = Zone::from_image(&nzf::parse(&img).unwrap()).unwrap();
    z.ident = Arc::new(ViewIdent {
        zone_id: format!("z-{tag}").into(),
        family_id: "fam".into(),
        view_name: name.into(),
        config_revision: 1,
    });
    z.match_cidrs = cidrs.to_vec();
    Arc::new(z)
}

fn set(views: &[Vec<IpNet>]) -> AuthSet {
    let mut zones = vec![view("", &[], 0)];
    for (i, c) in views.iter().enumerate() {
        zones.push(view(&format!("v{i}"), c, i as u8 + 1));
    }
    AuthSet::from_zones(zones).unwrap()
}

/// `nviews` views of `per` IPv4 CIDRs each from chains of nested prefixes; also the deepest
/// chains' addresses.
fn big(r: &mut Rng, nviews: usize, per: usize) -> (Vec<Vec<IpNet>>, Vec<IpAddr>) {
    let mut views: Vec<Vec<IpNet>> = vec![Vec::new(); nviews];
    let mut seen: HashSet<IpNet> = HashSet::new();
    let mut deep: Vec<(usize, IpAddr)> = Vec::new();
    let mut guard = 0;
    while views.iter().any(|v| v.len() < per) && guard < 1_000_000 {
        guard += 1;
        let addr = (r.next() >> 32) as u32;
        let mut len = 4 + r.below(8);
        let mut made = 0;
        for _ in 0..1 + r.below(12) {
            if len > 32 {
                break;
            }
            let vi = r.below(nviews);
            let net = v4_net(addr, len as u8);
            if views[vi].len() < per && seen.insert(net) {
                views[vi].push(net);
                made += 1;
            }
            len += 1 + r.below(3);
        }
        deep.push((made, IpAddr::from(addr.to_be_bytes())));
    }
    deep.sort_by_key(|d| std::cmp::Reverse(d.0));
    deep.truncate(256);
    (views, deep.into_iter().map(|d| d.1).collect())
}

fn clients(r: &mut Rng, n: usize, deep: &[IpAddr]) -> Vec<IpAddr> {
    (0..n)
        .map(|_| {
            if !deep.is_empty() && r.next() & 1 == 0 {
                deep[r.below(deep.len())]
            } else {
                IpAddr::from(((r.next() >> 32) as u32).to_be_bytes())
            }
        })
        .collect()
}

fn query() -> Vec<u8> {
    let mut b = vec![0x12, 0x34, 0x01, 0x00, 0, 1, 0, 0, 0, 0, 0, 0];
    b.extend_from_slice(&from_ascii("www.example.test.").unwrap());
    b.extend_from_slice(&[0, 1, 0, 1]);
    b
}

struct Config {
    name: &'static str,
    set: AuthSet,
    clients: Vec<IpAddr>,
}

fn pass(c: &Config, acl: &Acl, packet: &[u8]) -> f64 {
    let set = std::hint::black_box(&c.set);
    let q = Question::parse(packet).unwrap();
    let mut out = [0u8; 512];
    let mut key = [0u8; 255];
    let key = lowercase_into(q.qname, &mut key).to_vec();
    let t = Instant::now();
    let mut sum = 0usize;
    for &client in &c.clients {
        let client = std::hint::black_box(client);
        let family = set.find_for_query(&key, q.qtype).unwrap();
        let zone = family.select(client);
        if !(acl.allows_all() || acl.allows(client)) {
            continue;
        }
        let limits = Limits {
            max_len: out.len(),
            recursion_available: false,
            client,
            default_acl: Some(acl),
            select_failures: None,
            sig_expired: None,
        };
        if let Served::Done(n) = respond_in(set, zone, &q, &mut out, limits) {
            sum += n;
        }
    }
    let ns = t.elapsed().as_nanos() as f64 / c.clients.len() as f64;
    std::hint::black_box(sum);
    ns
}

fn median(mut v: Vec<f64>) -> f64 {
    v.sort_by(f64::total_cmp);
    v[v.len() / 2]
}

fn main() {
    let mut rounds = 15usize;
    let mut queries = 1usize << 19;
    let mut json = None;
    let mut args = std::env::args().skip(1);
    while let Some(a) = args.next() {
        match a.as_str() {
            "--rounds" => rounds = args.next().unwrap().parse().unwrap(),
            "--queries" => queries = args.next().unwrap().parse().unwrap(),
            "--json" => json = args.next(),
            other => panic!("unknown argument {other}"),
        }
    }
    let mut r = Rng(1);
    let (v32, deep) = big(&mut r, 31, 128);
    let c = clients(&mut r, queries, &deep);
    let two = vec![
        vec![v4_net(10 << 24, 8)],
        vec![v4_net(172 << 24 | 16 << 16, 12)],
    ];
    let cfgs = [
        Config {
            name: "default_only",
            set: set(&[]),
            clients: c.clone(),
        },
        Config {
            name: "views_2",
            set: set(&two),
            clients: c.clone(),
        },
        Config {
            name: "views_32x128",
            set: set(&v32),
            clients: c,
        },
    ];
    let acl = Acl::any();
    let packet = query();
    for c in &cfgs {
        pass(c, &acl, &packet);
    }
    let mut samples: Vec<Vec<f64>> = vec![Vec::new(); cfgs.len()];
    for _ in 0..rounds {
        for (i, c) in cfgs.iter().enumerate() {
            samples[i].push(pass(c, &acl, &packet));
        }
    }
    let med: Vec<f64> = samples.iter().cloned().map(median).collect();
    for (c, m) in cfgs.iter().zip(&med) {
        eprintln!(
            "{:<14} {:>8.2} ns/query  ratio {:.3}",
            c.name,
            m,
            m / med[0]
        );
    }
    let report = serde_json::json!({
        "rounds": rounds,
        "queries": queries,
        "median_ns": { "default_only": med[0], "views_2": med[1], "views_32x128": med[2] },
        "ratio_views_2_over_default_only": med[1] / med[0],
        "ratio_views_32x128_over_default_only": med[2] / med[0],
    });
    println!("{}", serde_json::to_string_pretty(&report).unwrap());
    if let Some(p) = json {
        std::fs::write(p, report.to_string()).unwrap();
    }
}
