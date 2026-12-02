//! Split-horizon DNS: zone transfers, NOTIFY in and out, and UPDATE are bound to a view by the
//! TSIG key, never by source address. An unsigned or unbound request in a split family is refused,
//! and nothing falls back to the default view.

use hickory_proto::op::{Message, MessageType, OpCode, Query, ResponseCode};
use hickory_proto::rr::rdata::SOA;
use hickory_proto::rr::{DNSClass, Name, RData, Record, RecordType};
use nexora_engine::authoritative::msg::Question;
use nexora_engine::authoritative::name::from_ascii;
use nexora_engine::authoritative::notify_in::{NotifySink, handle_notify};
use nexora_engine::authoritative::notify_out::plan_notifies;
use nexora_engine::authoritative::nzf;
use nexora_engine::authoritative::set::AuthSet;
use nexora_engine::authoritative::update::{UpdateForwarder, handle_update_with_set};
use nexora_engine::authoritative::xfr::{Plan, authorize_and_plan};
use nexora_engine::authoritative::zone::{DeltaRecords, ViewIdent, Zone};
use nexora_engine::proto;
use nexora_engine::runtime::Runtime;
use nexora_engine::tsig::{KeyRing, sign_request};
use std::future::Future;
use std::net::IpAddr;
use std::pin::Pin;
use std::sync::{Arc, Mutex};

const FULL: &[u8] = include_bytes!("../../testdata/nzf/basic-full.nzf");
const DELTA: &[u8] = include_bytes!("../../testdata/nzf/basic-delta.nzf");
const NOW: u64 = 1757750400;
const ORIGIN: &str = "example.test.";

fn ring() -> KeyRing {
    let ring = KeyRing::default();
    ring.apply(proto::KeyMaterial {
        tsig_keys: ["key-def", "key-a", "key-b", "key-c"]
            .iter()
            .enumerate()
            .map(|(i, n)| proto::TsigSecret {
                name: format!("{n}."),
                algorithm: proto::TsigAlgorithm::HmacSha256 as i32,
                secret: (0u8..32).map(|b| b.wrapping_add(i as u8)).collect(),
            })
            .collect(),
    });
    ring
}

fn wire(name: &str) -> Box<[u8]> {
    from_ascii(name).unwrap().into()
}

/// The base zone at serial ...01 (no journal).
fn old_zone() -> Zone {
    Zone::from_image(&nzf::parse(FULL).unwrap()).unwrap()
}

/// The base zone after the delta, serial ...02, with its one-step journal.
fn new_zone() -> Zone {
    let parsed = nzf::parse(DELTA).unwrap();
    let mut z = old_zone().apply(&parsed).unwrap();
    z.deltas = vec![Arc::new(DeltaRecords::from_parsed(&parsed))];
    z
}

struct View {
    id: &'static str,
    name: &'static str,
    revision: u64,
    cidrs: &'static [&'static str],
    bind: &'static [&'static str],
    update: &'static [&'static str],
}

fn view(mut z: Zone, v: &View) -> Arc<Zone> {
    z.ident = Arc::new(ViewIdent {
        zone_id: v.id.into(),
        family_id: "fam".into(),
        view_name: v.name.into(),
        config_revision: v.revision,
    });
    z.match_cidrs = v.cidrs.iter().map(|c| c.parse().unwrap()).collect();
    z.transfer_bind_keys = v.bind.iter().map(|k| wire(k)).collect();
    z.update_keys = v.update.iter().map(|k| wire(k)).collect();
    z.transfer_allow = vec![
        "127.0.0.1/32".parse().unwrap(),
        "10.0.0.0/8".parse().unwrap(),
    ];
    // Every view of a split family requires its own key.
    z.transfer_key = v.bind.first().or(v.update.first()).map(|k| wire(k));
    Arc::new(z)
}

const DEF: View = View {
    id: "z-def",
    name: "",
    revision: 3,
    cidrs: &[],
    bind: &["key-def."],
    update: &["key-def."],
};
const A: View = View {
    id: "z-a",
    name: "a",
    revision: 7,
    cidrs: &["10.1.0.0/16"],
    bind: &["key-a."],
    update: &["key-a."],
};
const B: View = View {
    id: "z-b",
    name: "b",
    revision: 9,
    cidrs: &["10.2.0.0/16"],
    bind: &["key-b."],
    update: &["key-b."],
};

/// Default and A hold the old data, B the new data with a journal.
fn split_set() -> AuthSet {
    AuthSet::from_zones(vec![
        view(old_zone(), &DEF),
        view(old_zone(), &A),
        view(new_zone(), &B),
    ])
    .unwrap()
}

fn runtime(set: AuthSet) -> Runtime {
    let mut rt = Runtime::initial();
    rt.auth = Arc::new(set);
    rt
}

fn query(qtype: RecordType, client_serial: Option<u32>) -> Vec<u8> {
    let name = Name::from_ascii(ORIGIN).unwrap();
    let mut m = Message::new(0x5151, MessageType::Query, OpCode::Query);
    m.add_query(Query::query(name.clone(), qtype));
    if let Some(s) = client_serial {
        let soa = SOA::new(name.clone(), name.clone(), s, 0, 0, 0, 0);
        let mut r = Record::from_rdata(name, 0, RData::SOA(soa));
        r.dns_class = DNSClass::IN;
        m.authorities.push(r);
    }
    m.to_vec().unwrap()
}

fn signed(key: &str, raw: &[u8]) -> Vec<u8> {
    let key = ring().get(&wire(key)).unwrap();
    let mut v = raw.to_vec();
    sign_request(&mut v, &key, NOW);
    v
}

fn plan(rt: &Runtime, raw: &[u8], client: &str) -> Plan {
    let q = Question::parse(raw).unwrap();
    let client: IpAddr = client.parse().unwrap();
    authorize_and_plan(rt, &ring(), raw, &q, client, true, NOW).0
}

/// The zone id a plan serves, or the refusal rcode.
fn served(p: &Plan) -> Result<&str, u8> {
    match p {
        Plan::Full(z) | Plan::UpToDate(z) | Plan::Incremental(z, _) => Ok(&z.ident.zone_id),
        Plan::Refused(c) => Err(*c),
        Plan::TsigError(_) => Err(255),
    }
}

// ---- transfers ----

#[test]
fn a_transfer_gets_the_view_its_key_is_bound_to() {
    let rt = runtime(split_set());
    let axfr = query(RecordType::AXFR, None);
    // 127.0.0.1 is in no named view's CIDRs; a bound key selects its view regardless.
    assert_eq!(
        served(&plan(&rt, &signed("key-a.", &axfr), "127.0.0.1")),
        Ok("z-a")
    );
    assert_eq!(
        served(&plan(&rt, &signed("key-b.", &axfr), "127.0.0.1")),
        Ok("z-b")
    );
    assert_eq!(
        served(&plan(&rt, &signed("key-def.", &axfr), "127.0.0.1")),
        Ok("z-def"),
        "the default view is bound like any other"
    );
    // View B's data really is what B's key receives.
    let Plan::Full(z) = plan(&rt, &signed("key-b.", &axfr), "127.0.0.1") else {
        panic!("expected a full transfer")
    };
    assert_eq!(z.serial(), new_zone().serial());
    let Plan::Full(z) = plan(&rt, &signed("key-a.", &axfr), "127.0.0.1") else {
        panic!("expected a full transfer")
    };
    assert_eq!(z.serial(), old_zone().serial());
}

#[test]
fn unsigned_or_unusable_transfers_in_a_split_family_are_refused() {
    let rt = runtime(split_set());
    let axfr = query(RecordType::AXFR, None);
    assert_eq!(served(&plan(&rt, &axfr, "127.0.0.1")), Err(5), "unsigned");
    // A source inside view A's CIDRs must not give an unsigned request A (or anything).
    assert_eq!(served(&plan(&rt, &axfr, "10.1.0.5")), Err(5), "unsigned");
    let mut tampered = signed("key-a.", &axfr);
    tampered[2] ^= 0x01;
    assert_eq!(
        served(&plan(&rt, &tampered, "127.0.0.1")),
        Err(255),
        "a bad MAC is a TSIG error"
    );
    let ixfr = query(RecordType::IXFR, Some(2026091301));
    assert_eq!(served(&plan(&rt, &ixfr, "127.0.0.1")), Err(5));
}

/// Views A and B hold their own transfer key but neither binds it.
fn unbound_set() -> AuthSet {
    let unbound = |v: &View, key: &str| {
        let mut z = (*view(
            if v.id == "z-b" {
                new_zone()
            } else {
                old_zone()
            },
            &View { bind: &[], ..*v },
        ))
        .clone();
        z.transfer_key = Some(wire(key));
        Arc::new(z)
    };
    AuthSet::from_zones(vec![
        view(old_zone(), &DEF),
        unbound(&A, "key-a."),
        unbound(&B, "key-b."),
    ])
    .unwrap()
}

#[test]
fn without_a_binding_the_source_selects_and_the_views_own_key_authorises() {
    let rt = runtime(unbound_set());
    let axfr = query(RecordType::AXFR, None);
    assert_eq!(
        served(&plan(&rt, &signed("key-a.", &axfr), "10.1.0.5")),
        Ok("z-a")
    );
    assert_eq!(
        served(&plan(&rt, &signed("key-b.", &axfr), "10.2.0.5")),
        Ok("z-b")
    );
    assert_eq!(
        served(&plan(&rt, &signed("key-a.", &axfr), "::ffff:10.1.0.5")),
        Ok("z-a"),
        "an IPv4-mapped client is matched as IPv4"
    );
    // A's key from B's CIDRs: B is selected and B's key policy refuses; A is not tried.
    assert_eq!(
        served(&plan(&rt, &signed("key-a.", &axfr), "10.2.0.5")),
        Err(5)
    );
}

#[test]
fn a_bound_key_overrides_the_source() {
    let rt = runtime(split_set());
    let axfr = query(RecordType::AXFR, None);
    // 10.1.0.5 is view A's source range, yet B's bound key selects B.
    assert_eq!(
        served(&plan(&rt, &signed("key-b.", &axfr), "10.1.0.5")),
        Ok("z-b")
    );
    assert_eq!(
        served(&plan(&rt, &signed("key-a.", &axfr), "10.2.0.5")),
        Ok("z-a")
    );
}

#[test]
fn an_unbound_valid_key_from_another_views_range_is_refused() {
    let rt = runtime(split_set());
    let axfr = query(RecordType::AXFR, None);
    // key-c verifies but is bound to nothing: the source selects A, and A requires key-a.
    assert_eq!(
        served(&plan(&rt, &signed("key-c.", &axfr), "10.1.0.5")),
        Err(5)
    );
    assert_eq!(
        served(&plan(&rt, &signed("key-c.", &axfr), "127.0.0.1")),
        Err(5),
        "and the default view requires its own key too"
    );
}

#[test]
fn an_ambiguous_binding_is_refused_without_trying_another_view() {
    let both = |v: &View, z: Zone| {
        view(
            z,
            &View {
                bind: &["key-c."],
                ..*v
            },
        )
    };
    let set = AuthSet::from_zones(vec![
        view(old_zone(), &DEF),
        both(&A, old_zone()),
        both(&B, new_zone()),
    ])
    .unwrap();
    let rt = runtime(set);
    let axfr = signed("key-c.", &query(RecordType::AXFR, None));
    assert_eq!(served(&plan(&rt, &axfr, "10.1.0.5")), Err(5));
    assert_eq!(served(&plan(&rt, &axfr, "127.0.0.1")), Err(5));
}

#[test]
fn the_transfer_acl_still_applies_on_top_of_the_key() {
    let rt = runtime(split_set());
    let axfr = signed("key-a.", &query(RecordType::AXFR, None));
    assert_eq!(served(&plan(&rt, &axfr, "127.0.0.1")), Ok("z-a"));
    // Outside the view's ACL: refused, with no fallback to another view.
    assert_eq!(served(&plan(&rt, &axfr, "192.0.2.9")), Err(5));
}

#[test]
fn ixfr_comes_from_the_selected_views_journal_only() {
    let rt = runtime(split_set());
    let ixfr = query(RecordType::IXFR, Some(2026091301));
    // B (serial ...02) has the 01 -> 02 delta in its journal.
    let p = plan(&rt, &signed("key-b.", &ixfr), "127.0.0.1");
    assert!(
        matches!(&p, Plan::Incremental(z, 0) if &*z.ident.zone_id == "z-b"),
        "{p:?}"
    );
    // A is itself at serial 01: nothing to send, and B's journal is not consulted.
    let p = plan(&rt, &signed("key-a.", &ixfr), "127.0.0.1");
    assert!(
        matches!(&p, Plan::UpToDate(z) if &*z.ident.zone_id == "z-a"),
        "{p:?}"
    );
}

#[test]
fn an_unavailable_view_refuses_transfers_with_servfail() {
    let mut b = (*view(new_zone(), &B)).clone();
    b.unavailable = true;
    let set = AuthSet::from_zones(vec![
        view(old_zone(), &DEF),
        view(old_zone(), &A),
        Arc::new(b),
    ])
    .unwrap();
    let rt = runtime(set);
    let axfr = query(RecordType::AXFR, None);
    assert_eq!(
        served(&plan(&rt, &signed("key-b.", &axfr), "127.0.0.1")),
        Err(2)
    );
    assert_eq!(
        served(&plan(&rt, &signed("key-a.", &axfr), "127.0.0.1")),
        Ok("z-a"),
        "siblings are unaffected"
    );
}

#[test]
fn default_only_transfers_keep_todays_behaviour() {
    let mut z = new_zone();
    z.transfer_allow = vec!["127.0.0.1/32".parse().unwrap()];
    let rt = runtime(AuthSet::from_zones(vec![Arc::new(z.clone())]).unwrap());
    let axfr = query(RecordType::AXFR, None);
    // No key required, no binding needed: unsigned from an allowed address is served.
    assert!(matches!(plan(&rt, &axfr, "127.0.0.1"), Plan::Full(_)));
    assert!(matches!(plan(&rt, &axfr, "192.0.2.1"), Plan::Refused(5)));
    // A configured key is still required.
    z.transfer_key = Some(wire("key-a."));
    let rt = runtime(AuthSet::from_zones(vec![Arc::new(z.clone())]).unwrap());
    assert!(matches!(plan(&rt, &axfr, "127.0.0.1"), Plan::Refused(5)));
    assert!(matches!(
        plan(&rt, &signed("key-a.", &axfr), "127.0.0.1"),
        Plan::Full(_)
    ));
    // An expired view answers SERVFAIL.
    z.expired = true;
    let rt = runtime(AuthSet::from_zones(vec![Arc::new(z)]).unwrap());
    assert!(matches!(
        plan(&rt, &signed("key-a.", &axfr), "127.0.0.1"),
        Plan::Refused(2)
    ));
}

// ---- NOTIFY in ----

#[derive(Default)]
struct Captured(Mutex<Vec<proto::NotifyReceived>>);
impl NotifySink for Captured {
    fn notify(&self, ev: proto::NotifyReceived) -> bool {
        self.0.lock().unwrap().push(ev);
        true
    }
}

fn notify_msg() -> Vec<u8> {
    let mut m = Message::new(0x7777, MessageType::Query, OpCode::Notify);
    m.metadata.authoritative = true;
    m.add_query(Query::query(
        Name::from_ascii(ORIGIN).unwrap(),
        RecordType::SOA,
    ));
    m.to_vec().unwrap()
}

/// Secondary views DEF, A and B fed from one upstream address, told apart by key only.
fn secondary_split(a_key: &str) -> AuthSet {
    let primary: std::net::SocketAddr = "192.0.2.53:53".parse().unwrap();
    let sec = |v: &View, key: &str| {
        let mut z = (*view(old_zone(), v)).clone();
        z.set_secondary_primaries(vec![(primary, Some(wire(key)))]);
        Arc::new(z)
    };
    AuthSet::from_zones(vec![
        sec(&DEF, "key-def."),
        sec(&A, a_key),
        sec(&B, "key-b."),
    ])
    .unwrap()
}

fn notify(set: &AuthSet, msg: &[u8], from: &str) -> (ResponseCode, Vec<proto::NotifyReceived>) {
    let sink = Captured::default();
    let resp = handle_notify(msg, from.parse().unwrap(), set, &ring(), &sink, NOW);
    let rcode = Message::from_vec(&resp).unwrap().metadata.response_code;
    let evs = std::mem::take(&mut *sink.0.lock().unwrap());
    (rcode, evs)
}

#[test]
fn notify_in_identifies_the_view_by_its_tsig_key() {
    let set = secondary_split("key-a.");
    let from = "192.0.2.53:40000";
    let (rc, evs) = notify(&set, &signed("key-a.", &notify_msg()), from);
    assert_eq!(rc, ResponseCode::NoError);
    assert_eq!(evs.len(), 1);
    assert_eq!(evs[0].zone, ORIGIN);
    assert_eq!(evs[0].zone_id, "z-a");
    assert_eq!(evs[0].tsig_key, "key-a.");
    assert_eq!(evs[0].config_revision, 7);
    let (_, evs) = notify(&set, &signed("key-b.", &notify_msg()), from);
    assert_eq!(
        (evs[0].zone_id.as_str(), evs[0].config_revision),
        ("z-b", 9)
    );
    let (_, evs) = notify(&set, &signed("key-def.", &notify_msg()), from);
    assert_eq!(evs[0].zone_id, "z-def");
}

#[test]
fn unsigned_unbound_or_ambiguous_notify_in_a_split_family_wakes_nothing() {
    let set = secondary_split("key-a.");
    let from = "192.0.2.53:40000";
    let (rc, evs) = notify(&set, &notify_msg(), from);
    assert_eq!(rc, ResponseCode::Refused, "unsigned");
    assert!(evs.is_empty());
    let (rc, evs) = notify(&set, &signed("key-c.", &notify_msg()), from);
    assert_eq!(rc, ResponseCode::Refused, "a key no view lists");
    assert!(evs.is_empty());
    let (rc, evs) = notify(&set, &signed("key-a.", &notify_msg()), "198.51.100.1:40000");
    assert_eq!(rc, ResponseCode::Refused, "right key, wrong source");
    assert!(evs.is_empty());
    // Two views accepting the same (source, key) cannot be told apart: refused.
    let ambiguous = secondary_split("key-b.");
    let (rc, evs) = notify(&ambiguous, &signed("key-b.", &notify_msg()), from);
    assert_eq!(rc, ResponseCode::Refused);
    assert!(evs.is_empty());
}

#[test]
fn default_only_notify_forwards_the_zone_id_when_known() {
    let mut z = old_zone();
    z.set_secondary_primaries(vec![("192.0.2.53:53".parse().unwrap(), None)]);
    let legacy = AuthSet::from_zones(vec![Arc::new(z.clone())]).unwrap();
    let (rc, evs) = notify(&legacy, &notify_msg(), "192.0.2.53:1");
    assert_eq!(rc, ResponseCode::NoError, "unsigned stays accepted");
    assert_eq!(
        (evs[0].zone_id.as_str(), evs[0].tsig_key.as_str()),
        ("", "")
    );
    let known = AuthSet::from_zones(vec![view(
        z,
        &View {
            id: "z-only",
            name: "",
            revision: 5,
            cidrs: &[],
            bind: &[],
            update: &[],
        },
    )])
    .unwrap();
    let mut z = (**known.by_id("z-only").unwrap()).clone();
    z.set_secondary_primaries(vec![("192.0.2.53:53".parse().unwrap(), None)]);
    let known = AuthSet::from_zones(vec![Arc::new(z)]).unwrap();
    let (_, evs) = notify(&known, &signed("key-a.", &notify_msg()), "192.0.2.53:1");
    assert_eq!(evs[0].zone_id, "z-only");
    assert_eq!(evs[0].config_revision, 5);
    assert_eq!(evs[0].tsig_key, "key-a.");
}

// ---- NOTIFY out ----

fn notifying(v: &View, z: Zone, targets: &[(&str, Option<&str>)]) -> Arc<Zone> {
    let mut z = (*view(z, v)).clone();
    z.notify = targets
        .iter()
        .map(|(a, k)| (a.parse().unwrap(), k.map(wire)))
        .collect();
    Arc::new(z)
}

#[test]
fn outbound_notify_goes_per_view_to_that_views_targets_only() {
    let set = AuthSet::from_zones(vec![
        notifying(&DEF, old_zone(), &[("192.0.2.1:53", Some("key-def."))]),
        notifying(&A, old_zone(), &[("192.0.2.2:53", Some("key-a."))]),
        notifying(
            &B,
            new_zone(),
            &[("192.0.2.3:53", Some("key-b.")), ("192.0.2.4:53", None)],
        ),
    ])
    .unwrap();
    let ids = |v: &[&str]| -> Vec<(Arc<str>, u32)> { v.iter().map(|i| ((*i).into(), 1)).collect() };

    let only_a = plan_notifies(&set, &ids(&["z-a"]));
    assert_eq!(only_a.len(), 1);
    assert_eq!(&*only_a[0].view, "z-a");
    assert_eq!(
        only_a[0].targets,
        vec![("192.0.2.2:53".parse().unwrap(), Some(wire("key-a.")))]
    );

    let both = plan_notifies(&set, &ids(&["z-a", "z-b"]));
    assert_eq!(both.len(), 2);
    let b = both.iter().find(|n| &*n.view == "z-b").unwrap();
    assert_eq!(b.targets.len(), 2);
    assert!(
        b.targets
            .iter()
            .all(|(t, _)| t.ip().to_string() != "192.0.2.2"),
        "A's target never gets B's NOTIFY"
    );
    assert!(plan_notifies(&set, &ids(&["gone"])).is_empty());
}

#[test]
fn an_unavailable_view_never_notifies() {
    let mut b = (*notifying(&B, new_zone(), &[("192.0.2.3:53", None)])).clone();
    b.unavailable = true;
    let set = AuthSet::from_zones(vec![
        notifying(&DEF, old_zone(), &[("192.0.2.1:53", None)]),
        Arc::new(b),
    ])
    .unwrap();
    let changed: Vec<(Arc<str>, u32)> = vec![("z-b".into(), 1), ("z-def".into(), 1)];
    let plans = plan_notifies(&set, &changed);
    assert_eq!(plans.len(), 1);
    assert_eq!(&*plans[0].view, "z-def");
}

// ---- UPDATE ----

struct Fwd {
    seen: Mutex<Vec<proto::UpdateRequest>>,
}
impl UpdateForwarder for Fwd {
    fn forward(
        &self,
        req: proto::UpdateRequest,
    ) -> Pin<Box<dyn Future<Output = Option<proto::UpdateResult>> + Send + '_>> {
        let id = req.request_id.clone();
        self.seen.lock().unwrap().push(req);
        Box::pin(async move {
            Some(proto::UpdateResult {
                request_id: id,
                rcode: 0,
                detail: String::new(),
            })
        })
    }
}

/// An UPDATE for the zone carrying a prerequisite (RFC 2136 §2.4: name must exist).
fn update_msg() -> Vec<u8> {
    let mut m = Message::new(0x2222, MessageType::Query, OpCode::Update);
    m.add_query(Query::query(
        Name::from_ascii(ORIGIN).unwrap(),
        RecordType::SOA,
    ));
    let mut prereq = Record::from_rdata(
        Name::from_ascii("www.example.test.").unwrap(),
        0,
        RData::A("192.0.2.80".parse().unwrap()),
    );
    prereq.dns_class = DNSClass::ANY;
    m.answers.push(prereq);
    m.to_vec().unwrap()
}

async fn update_from(
    set: AuthSet,
    msg: Vec<u8>,
    client: &str,
) -> (ResponseCode, Vec<proto::UpdateRequest>) {
    let fwd = Arc::new(Fwd {
        seen: Mutex::new(vec![]),
    });
    let resp = handle_update_with_set(
        msg,
        client.parse().unwrap(),
        Arc::new(set),
        Arc::new(ring()),
        fwd.clone(),
        NOW,
    )
    .await;
    let rcode = Message::from_vec(&resp).unwrap().metadata.response_code;
    let seen = std::mem::take(&mut *fwd.seen.lock().unwrap());
    (rcode, seen)
}

#[tokio::test]
async fn update_is_selected_by_source_and_forwards_the_view_and_the_source() {
    let raw = update_msg();
    let (rc, seen) = update_from(split_set(), signed("key-a.", &raw), "10.1.0.5:5353").await;
    assert_eq!(rc, ResponseCode::NoError);
    assert_eq!(seen.len(), 1);
    assert_eq!(seen[0].zone_id, "z-a");
    assert_eq!(seen[0].config_revision, 7);
    assert_eq!(seen[0].tsig_key, "key-a.");
    assert_eq!(seen[0].client, "10.1.0.5:5353", "the observed source");
    // The prerequisite travels with the message for management to evaluate on that view.
    let parsed = Message::from_vec(&seen[0].message).unwrap();
    assert_eq!(parsed.answers.len(), 1);

    let (_, seen) = update_from(split_set(), signed("key-b.", &raw), "10.2.0.5:5353").await;
    assert_eq!(
        (seen[0].zone_id.as_str(), seen[0].config_revision),
        ("z-b", 9)
    );
    let (_, seen) = update_from(split_set(), signed("key-def.", &raw), "127.0.0.1:5353").await;
    assert_eq!(
        seen[0].zone_id, "z-def",
        "no matching CIDR: the default view"
    );
    let (_, seen) = update_from(split_set(), signed("key-a.", &raw), "[::ffff:10.1.0.5]:53").await;
    assert_eq!(
        seen[0].zone_id, "z-a",
        "an IPv4-mapped source is matched as IPv4"
    );
}

#[tokio::test]
async fn another_views_valid_key_from_this_source_is_refused() {
    let raw = update_msg();
    // key-b is B's UPDATE key (and transfer binding), but the source selects A.
    let (rc, seen) = update_from(split_set(), signed("key-b.", &raw), "10.1.0.5:5353").await;
    assert_eq!(rc, ResponseCode::Refused);
    assert!(seen.is_empty(), "never rerouted to B by the key");
    let (rc, seen) = update_from(split_set(), signed("key-a.", &raw), "127.0.0.1:5353").await;
    assert_eq!(
        rc,
        ResponseCode::Refused,
        "A's key from the default's range"
    );
    assert!(seen.is_empty());
}

#[tokio::test]
async fn unsigned_or_unlisted_update_in_a_split_family_is_refused() {
    let raw = update_msg();
    let (rc, seen) = update_from(split_set(), raw.clone(), "10.1.0.5:5353").await;
    assert_eq!(rc, ResponseCode::Refused, "unsigned");
    assert!(seen.is_empty());
    let (rc, seen) = update_from(split_set(), signed("key-c.", &raw), "10.1.0.5:5353").await;
    assert_eq!(rc, ResponseCode::Refused, "a key no view lists");
    assert!(seen.is_empty());
}

#[tokio::test]
async fn update_for_a_secondary_or_unavailable_view_is_not_rerouted() {
    let raw = update_msg();
    let mut a = (*view(old_zone(), &A)).clone();
    a.secondary = true;
    let set = AuthSet::from_zones(vec![
        view(old_zone(), &DEF),
        Arc::new(a),
        view(new_zone(), &B),
    ])
    .unwrap();
    let (rc, seen) = update_from(set, signed("key-a.", &raw), "10.1.0.5:5353").await;
    assert_eq!(rc, ResponseCode::Refused);
    assert!(seen.is_empty(), "never rerouted to a primary sibling");

    let mut b = (*view(new_zone(), &B)).clone();
    b.unavailable = true;
    let set = AuthSet::from_zones(vec![
        view(old_zone(), &DEF),
        view(old_zone(), &A),
        Arc::new(b),
    ])
    .unwrap();
    let (rc, seen) = update_from(set, signed("key-b.", &raw), "10.2.0.5:5353").await;
    assert_eq!(rc, ResponseCode::ServFail);
    assert!(seen.is_empty());
}

#[tokio::test]
async fn update_source_policy_is_the_selected_views() {
    let mut a = (*view(old_zone(), &A)).clone();
    a.update_allow = Some(nexora_engine::acl::Acl::parse(&["10.1.0.0/24".to_string()]).unwrap());
    let set = AuthSet::from_zones(vec![
        view(old_zone(), &DEF),
        Arc::new(a),
        view(new_zone(), &B),
    ])
    .unwrap();
    let raw = signed("key-a.", &update_msg());
    let (rc, _) = update_from(set, raw, "10.1.9.9:5353").await;
    assert_eq!(
        rc,
        ResponseCode::Refused,
        "inside A's range, outside its update_allow"
    );
}

#[tokio::test]
async fn default_only_update_forwards_the_zone_id_unless_legacy() {
    let mut z = (*view(
        old_zone(),
        &View {
            id: "z-only",
            name: "",
            revision: 4,
            cidrs: &[],
            bind: &[],
            update: &["key-a."],
        },
    ))
    .clone();
    z.update_keys = vec![wire("key-a.")];
    let set = AuthSet::from_zones(vec![Arc::new(z)]).unwrap();
    let (rc, seen) = update_from(set, signed("key-a.", &update_msg()), "127.0.0.1:5353").await;
    assert_eq!(rc, ResponseCode::NoError);
    assert_eq!(
        (seen[0].zone_id.as_str(), seen[0].config_revision),
        ("z-only", 4)
    );

    let mut z = old_zone();
    z.update_keys = vec![wire("key-a.")];
    let set = AuthSet::from_zones(vec![Arc::new(z)]).unwrap();
    let (_, seen) = update_from(set, signed("key-a.", &update_msg()), "127.0.0.1:5353").await;
    assert_eq!(
        seen[0].zone_id, "",
        "no real id: management matches by name"
    );
}
