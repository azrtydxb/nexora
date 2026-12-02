//! View-aware answering: every query selects one view per family with the client address.

use super::answer::{Limits, Served, respond};
use super::msg::Question;
use super::name::from_ascii;
use super::nzf;
use super::set::AuthSet;
use super::zone::{ViewIdent, Zone, ZoneId};
use super::{T_A, T_CNAME, T_NS, T_SOA};
use crate::acl::Acl;
use hickory_proto::op::{Message, MessageType, OpCode, Query, ResponseCode};
use hickory_proto::rr::{Name, RData, RecordType};
use std::net::IpAddr;
use std::sync::Arc;
use std::sync::atomic::{AtomicU64, Ordering};

fn w(name: &str) -> Vec<u8> {
    from_ascii(name).unwrap()
}

/// An NZF1 full image of `origin` with SOA, NS and `extra` (owner, type, rdata) records.
fn image(origin: &str, extra: &[(String, u16, Vec<u8>)]) -> Vec<u8> {
    let mut soa = w(&format!("ns1.{origin}"));
    soa.extend_from_slice(&w(&format!("hostmaster.{origin}")));
    for v in [1u32, 7200, 3600, 1209600, 300] {
        soa.extend_from_slice(&v.to_be_bytes());
    }
    let mut recs: Vec<(String, u16, Vec<u8>)> = vec![
        (origin.into(), T_SOA, soa),
        (origin.into(), T_NS, w(&format!("ns1.{origin}"))),
        (format!("ns1.{origin}"), T_A, vec![192, 0, 2, 53]),
    ];
    recs.extend(extra.iter().cloned());
    let mut out = b"NZF1".to_vec();
    let o = w(origin);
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

/// One concrete view of `origin`: `www` is `10.0.0.<tag>`, and `only-<tag>` exists in this view
/// alone.
fn view(origin: &str, name: &str, cidrs: &[&str], tag: u8, cname_to: Option<&str>) -> Zone {
    let mut extra = vec![
        (format!("www.{origin}"), T_A, vec![10, 0, 0, tag]),
        (format!("only-{tag}.{origin}"), T_A, vec![10, 0, 1, tag]),
    ];
    if let Some(t) = cname_to {
        extra.push((format!("alias.{origin}"), T_CNAME, w(t)));
    }
    let img = image(origin, &extra);
    let mut z = Zone::from_image(&nzf::parse(&img).unwrap()).unwrap();
    let id: ZoneId = format!("{origin}{name}").into();
    z.ident = Arc::new(ViewIdent {
        zone_id: id,
        family_id: format!("fam-{origin}").into(),
        view_name: name.into(),
        config_revision: 1,
    });
    z.match_cidrs = cidrs.iter().map(|c| c.parse().unwrap()).collect();
    z
}

/// `a.test.`: default 1, `x` (10/8) 2, `y` (10.1/16) 3, aliasing into `b.test.`;
/// `b.test.`: default 11, `x` (10/8) 12. `y` clients therefore reach `b`'s `x` view.
/// `tweak` edits the views in that order.
fn two_families(tweak: impl FnOnce(&mut Vec<Zone>)) -> AuthSet {
    let to = Some("www.b.test.");
    let mut zones = vec![
        view("a.test.", "", &[], 1, to),
        view("a.test.", "x", &["10.0.0.0/8"], 2, to),
        view("a.test.", "y", &["10.1.0.0/16"], 3, to),
        view("b.test.", "", &[], 11, None),
        view("b.test.", "x", &["10.0.0.0/8"], 12, None),
    ];
    tweak(&mut zones);
    AuthSet::from_zones(zones.into_iter().map(Arc::new).collect()).unwrap()
}

fn ask(set: &AuthSet, client: &str, name: &str, failures: &AtomicU64) -> Message {
    ask_acl(set, client, name, failures, None)
}

fn ask_acl(
    set: &AuthSet,
    client: &str,
    name: &str,
    failures: &AtomicU64,
    acl: Option<&Acl>,
) -> Message {
    let mut m = Message::new(7, MessageType::Query, OpCode::Query);
    m.add_query(Query::query(Name::from_ascii(name).unwrap(), RecordType::A));
    let bytes = m.to_vec().unwrap();
    let q = Question::parse(&bytes).unwrap();
    let mut out = vec![0u8; 4096];
    let mut limits = Limits::new(4096, false, client.parse::<IpAddr>().unwrap());
    limits.select_failures = Some(failures);
    limits.default_acl = acl;
    match respond(set, &q, &mut out, limits) {
        Served::Done(n) => Message::from_vec(&out[..n]).unwrap(),
        Served::NotHosted => panic!("{name} not hosted"),
    }
}

/// The last octet of every A answer.
fn tags(m: &Message) -> Vec<u8> {
    m.answers
        .iter()
        .filter_map(|r| match &r.data {
            RData::A(a) => Some(a.0.octets()[3]),
            _ => None,
        })
        .collect()
}

#[test]
fn each_client_gets_its_own_view_with_longest_prefix_and_mapped_v4() {
    let set = two_families(|_| {});
    let f = AtomicU64::new(0);
    // Default, the /8 view, and the nested /16 view (longest prefix wins).
    for (client, tag) in [
        ("192.0.2.1", 1),
        ("10.9.9.9", 2),
        ("10.1.2.3", 3),
        ("10.0.255.255", 2),
        ("2001:db8::1", 1),
        // IPv4-mapped IPv6 counts as IPv4.
        ("::ffff:10.1.2.3", 3),
        ("::ffff:10.2.0.1", 2),
        ("::ffff:192.0.2.1", 1),
    ] {
        let r = ask(&set, client, "www.a.test.", &f);
        assert_eq!(r.metadata.response_code, ResponseCode::NoError, "{client}");
        assert_eq!(tags(&r), vec![tag], "{client}");
    }
    assert_eq!(f.load(Ordering::Relaxed), 0);
}

#[test]
fn a_name_missing_from_the_selected_view_is_nxdomain_even_if_default_has_it() {
    let set = two_families(|_| {});
    let f = AtomicU64::new(0);
    let d = ask(&set, "192.0.2.1", "only-1.a.test.", &f);
    assert_eq!(tags(&d), vec![1]);
    let x = ask(&set, "10.9.9.9", "only-1.a.test.", &f);
    assert_eq!(x.metadata.response_code, ResponseCode::NXDomain);
    assert!(x.answers.is_empty());
    let own = ask(&set, "10.9.9.9", "only-2.a.test.", &f);
    assert_eq!(tags(&own), vec![2]);
}

#[test]
fn a_cname_into_another_split_family_reselects_for_the_same_client() {
    let set = two_families(|_| {});
    let f = AtomicU64::new(0);
    // Default client: a's default alias, b's default www.
    let d = ask(&set, "192.0.2.1", "alias.a.test.", &f);
    assert_eq!(tags(&d), vec![11]);
    // 10.1/16 selects a.y, but b has no such view: b's x view (10/8) serves the tail.
    let y = ask(&set, "10.1.2.3", "alias.a.test.", &f);
    assert_eq!(tags(&y), vec![12]);
    assert_eq!(y.answers[0].record_type(), RecordType::CNAME);
    let x = ask(&set, "10.7.7.7", "alias.a.test.", &f);
    assert_eq!(tags(&x), vec![12]);
    assert!(x.metadata.authoritative);
}

#[test]
fn an_unavailable_selected_view_is_servfail_never_the_default() {
    let set = two_families(|z| z[1].unavailable = true);
    let f = AtomicU64::new(0);
    for client in ["10.9.9.9", "::ffff:10.9.9.9"] {
        let r = ask(&set, client, "www.a.test.", &f);
        assert_eq!(r.metadata.response_code, ResponseCode::ServFail, "{client}");
        assert!(r.answers.is_empty() && r.authorities.is_empty());
    }
    assert_eq!(f.load(Ordering::Relaxed), 2);
    // Neighbouring views are untouched.
    assert_eq!(tags(&ask(&set, "10.1.2.3", "www.a.test.", &f)), vec![3]);
    assert_eq!(tags(&ask(&set, "192.0.2.1", "www.a.test.", &f)), vec![1]);
    assert_eq!(f.load(Ordering::Relaxed), 2, "only failed selections count");
}

#[test]
fn an_expired_selected_view_is_servfail() {
    let set = two_families(|z| z[2].expired = true);
    let f = AtomicU64::new(0);
    let r = ask(&set, "10.1.2.3", "www.a.test.", &f);
    assert_eq!(r.metadata.response_code, ResponseCode::ServFail);
    assert!(r.answers.is_empty());
    assert_eq!(f.load(Ordering::Relaxed), 1);
    assert_eq!(tags(&ask(&set, "10.2.2.3", "www.a.test.", &f)), vec![2]);
}

#[test]
fn an_unavailable_view_reached_by_a_cname_hop_fails_the_whole_answer() {
    let set = two_families(|z| z[4].unavailable = true);
    let f = AtomicU64::new(0);
    let r = ask(&set, "10.7.7.7", "alias.a.test.", &f);
    assert_eq!(r.metadata.response_code, ResponseCode::ServFail);
    assert!(r.answers.is_empty(), "no partial chain, no default data");
    assert_eq!(f.load(Ordering::Relaxed), 1);
    assert_eq!(tags(&ask(&set, "192.0.2.1", "alias.a.test.", &f)), vec![11]);
}

#[test]
fn a_hop_applies_the_reselected_views_allow_query_and_stops_without_fallback() {
    let deny = Acl::parse(&["203.0.113.0/24".to_string()]).unwrap();
    let set = two_families(|z| z[4].allow_query = Some(deny));
    let f = AtomicU64::new(0);
    let r = ask(&set, "10.7.7.7", "alias.a.test.", &f);
    assert_eq!(r.metadata.response_code, ResponseCode::NoError);
    assert_eq!(r.answers.len(), 1, "the CNAME only");
    assert_eq!(r.answers[0].record_type(), RecordType::CNAME);
    assert_eq!(f.load(Ordering::Relaxed), 0);
    // The default client is unaffected.
    assert_eq!(tags(&ask(&set, "192.0.2.1", "alias.a.test.", &f)), vec![11]);
    // The runtime default ACL covers views without their own.
    let none = Acl::parse(&["198.51.100.0/24".to_string()]).unwrap();
    let r = ask_acl(&set, "192.0.2.1", "alias.a.test.", &f, Some(&none));
    assert_eq!(r.answers.len(), 1);
}

#[test]
fn repeated_alternating_queries_never_cross_views() {
    let set = two_families(|_| {});
    let f = AtomicU64::new(0);
    for _ in 0..50 {
        for (client, tag) in [("10.1.0.1", 3), ("192.0.2.9", 1), ("10.2.0.1", 2)] {
            assert_eq!(tags(&ask(&set, client, "www.a.test.", &f)), vec![tag]);
            let n = ask(&set, client, "nx.a.test.", &f);
            assert_eq!(n.metadata.response_code, ResponseCode::NXDomain);
        }
    }
}

#[test]
fn a_default_only_family_ignores_the_client() {
    let set = AuthSet::from_zones(vec![Arc::new(view("a.test.", "", &[], 1, None))]).unwrap();
    let f = AtomicU64::new(0);
    for client in ["10.1.2.3", "::1", "::ffff:10.1.2.3"] {
        assert_eq!(tags(&ask(&set, client, "www.a.test.", &f)), vec![1]);
    }
}

#[test]
fn an_unavailable_view_never_counts_a_signature_expiry() {
    let set = two_families(|z| z[1].unavailable = true);
    let (sel, exp) = (AtomicU64::new(0), AtomicU64::new(0));
    let mut m = Message::new(7, MessageType::Query, OpCode::Query);
    m.add_query(Query::query(
        Name::from_ascii("www.a.test.").unwrap(),
        RecordType::A,
    ));
    let bytes = m.to_vec().unwrap();
    let q = Question::parse(&bytes).unwrap();
    let mut out = vec![0u8; 4096];
    let mut limits = Limits::new(4096, false, "10.9.9.9".parse::<IpAddr>().unwrap());
    limits.select_failures = Some(&sel);
    limits.sig_expired = Some(&exp);
    assert!(matches!(
        respond(&set, &q, &mut out, limits),
        Served::Done(_)
    ));
    assert_eq!(sel.load(Ordering::Relaxed), 1);
    assert_eq!(exp.load(Ordering::Relaxed), 0);
}
