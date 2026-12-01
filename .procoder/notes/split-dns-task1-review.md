# Split-horizon DNS: Task 1 contract, call-site inventory and architecture review

Base: local `main` at `0b7f86f`. The checkout is on `chore/record-open-decisions`, which differs from main only in `.procoder/ask/*`. Every `file:line` below is from that tree. Paths are relative to `/Users/pascal/Development/nexora`.

## 0. What the code does today

Three facts shape most of the design.

1. **Authoritative answers never enter a shared cache.** The authoritative stage runs before the recursion ACL, the filter, RPZ and the cache (`engine/src/server/mod.rs:441-458`). A hosted reply is marked `CacheOutcome::Auth` and returned. Responses are only cached on the miss path (`server/mod.rs:841`). So the answer cache (`engine/src/cache.rs:18-28` `CacheKey`), in-flight coalescing and the filter decision cache (`engine/src/filter/decisions.rs`, keyed by filter view and name) never see authoritative data. They need no view in their keys. Two guards are needed instead:
   - a regression test that authoritative answers are never inserted into these caches;
   - a fix for one real leak path: recursion that chases a CNAME into a hosted split family (section 2, R-1).
2. **Engine zone identity is name-only.** `AuthZone` has no zone ID (`proto/.../control.proto:477-495`). `AuthSet` is `FxHashMap<origin, Arc<Zone>>` and rejects duplicate origins (`engine/src/authoritative/set.rs:9-31`). The loader reuses the previous runtime's zone by origin (`loader.rs:146`). As soon as one origin has two views, that reuse becomes a cross-view substitution.
3. **Management already keys most mutable state by `zones.id`.** Records, images, journal, DNSSEC keys, signatures, ZONEMD status, refresh locks (`xfrin/scheduler.go:154`) and signing locks (`dnssec/maintainer.go:89`) all use it. Only three places resolve a zone by name: UPDATE (`dynupdate/apply.go:99` via `GetZoneByName`), NOTIFY (`xfrin/scheduler.go:207`) and the engine. Management transfers are done by the mgmt pod itself (`xfrin/refresh.go:133`, `:180`), not by engines.

## 1. Inventory of identity-sensitive call sites

Identity needed: **F** = family (logical origin), **V** = concrete view (`zones.id`), **O** = DNS origin only.

### Engine (Rust)

| Path                                                                                                                                                                                                                                | Needs            | What changes                                                                                                                                                                                                                                                                                    |
| ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ---------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `authoritative/set.rs:9-12, 20-31` `AuthSet{zones}` / `from_zones`                                                                                                                                                                  | F, V             | The map value becomes a `Family { default: Arc<Zone>, named: Box<[Arc<Zone>]>, matcher: Option<ViewMatcher> }`. Add a by-ID index `FxHashMap<ZoneId, Arc<Zone>>`. Duplicate origins are allowed only within one validated family.                                                               |
| `set.rs:38-40` `get(origin)`                                                                                                                                                                                                        | F→V              | Becomes `family(origin)`. Lifecycle callers use `by_id`.                                                                                                                                                                                                                                        |
| `set.rs:43-56` `find`                                                                                                                                                                                                               | F                | Unchanged walk; returns `&Family`.                                                                                                                                                                                                                                                              |
| `set.rs:59-68` `find_for_query` (DS at apex goes to the parent)                                                                                                                                                                     | F then V         | Keep the parent-side DS rule. Then select in the **parent** family with the same client (spec S-4). A child with no matching named view uses its own default.                                                                                                                                   |
| `set.rs:89` `zones()` and `telemetry/metrics.rs:842` gauge                                                                                                                                                                          | V                | Count concrete views. Add a bounded `nexora_auth_view_select_failures_total`.                                                                                                                                                                                                                   |
| `zone.rs:122-149` `Zone` fields                                                                                                                                                                                                     | V                | Add `ident: Arc<ViewIdent{zone_id, family_id, view_name, config_revision}>`, `transfer_bind_keys` and an availability state. The record tree is unchanged.                                                                                                                                      |
| `loader.rs:46-131` `validate`                                                                                                                                                                                                       | F                | Allow equal names only with a common `family_id`. Exactly one default per family. At most 32 views and 128 CIDRs. Reject mapped-IPv6 CIDRs and equal canonical prefixes. No family may be partial (`expired`/unavailable views are still listed).                                               |
| `loader.rs:143-152` reuse `prev.get(&origin)` and `changed` by origin                                                                                                                                                               | **V (critical)** | Reuse and delta-advance by `zone_id`, never by origin or serial. Otherwise view B silently reuses view A's tree when serials match. `changed` is keyed by view ID. If `zone_id` is absent (old management), fall back to the name, which is allowed only when the snapshot has no split family. |
| `loader.rs:179-191` `same_history` / reuse                                                                                                                                                                                          | V                | Same rule: the reuse candidate must have the same `zone_id`.                                                                                                                                                                                                                                    |
| `runtime.rs:72-76, 266-269, 292-294` (`auth`, `auth_changed`)                                                                                                                                                                       | V                | `auth_changed: Vec<(ZoneId, serial)>`. The whole candidate `AuthSet` (families and matchers) is built before the swap; this is already atomic.                                                                                                                                                  |
| `snapshot.rs:85-93, 146` (CIDR validation, `loader::validate`)                                                                                                                                                                      | F                | Also validate `match_cidrs`. Check `required_capabilities` (section 4).                                                                                                                                                                                                                         |
| `dispatch.rs:167-175` `query_allowed(zone)`                                                                                                                                                                                         | V                | Apply the **selected** view's `allow_query`. A refusal never retries another view.                                                                                                                                                                                                              |
| `dispatch.rs:192-197, 218-220` `fast` → `answer::respond(&rt.auth, …)`                                                                                                                                                              | F→V              | `find_for_query`, then `select(client)`, then ACL, then answer. Pass the client IP into `respond` so CNAME hops can re-select. Set the query-log view attribution (an `Arc` clone, no allocation).                                                                                              |
| `dispatch.rs:260` NOTIFY, `:269-276` UPDATE, `:284-317` unparsed / TSIG / transfer                                                                                                                                                  | F, V             | See designs (b) and (c).                                                                                                                                                                                                                                                                        |
| `dispatch.rs:338-398` `signed_query`                                                                                                                                                                                                | V                | Source selection, except: an SOA query at the family apex signed with a key bound to a transfer view selects that bound view (S-8). That view's transfer ACL still applies.                                                                                                                     |
| `answer.rs:66-80` `respond(set, …)`                                                                                                                                                                                                 | V                | Takes the already selected `&Zone` and the client. `first_zone.expired` gives SERVFAIL per view (already correct).                                                                                                                                                                              |
| `answer.rs:122` CNAME hop `set.find(next)`                                                                                                                                                                                          | F→V              | Re-select in the next family with the same source (S-4). **Gap that exists today:** the hop never checks the target zone's allow-query ACL (`respond` has no client). See Q7.                                                                                                                   |
| `lookup.rs`, `answer.rs:159-323` (wildcard, DNAME, referral, glue, negative answers, proofs)                                                                                                                                        | V                | No change. They operate on one `&Zone`, so isolation holds once selection is correct.                                                                                                                                                                                                           |
| `xfr.rs:50-63` `find_zone` (exact `get`), `:108-147` `authorize_and_plan`                                                                                                                                                           | F→V              | Design (b). `Plan` already holds an immutable `Arc<Zone>` for the whole stream (`xfr.rs:28-37`). IXFR history is in `Zone.deltas`, so it is per view.                                                                                                                                           |
| `xfr.rs:129` `IpNet::contains(client)`                                                                                                                                                                                              | V                | Normalise IPv4-mapped clients. The UDP path does not do it today (`server/udp.rs:291`).                                                                                                                                                                                                         |
| `update.rs:91-114` `set.get(zname)`, `UpdateRequest{zone:name}`                                                                                                                                                                     | V                | Select by source. A secondary is REFUSED without rerouting. Forward `zone_id` and `config_revision` (S-9).                                                                                                                                                                                      |
| `notify_in.rs:44-74`                                                                                                                                                                                                                | F→V              | Design (c). Today a primary with no configured key accepts any signer (`:50-55`); for split families the key must match exactly.                                                                                                                                                                |
| `notify_out.rs:18-25`, `state.rs:170-185` (`rt.auth.get(origin)` for each changed origin)                                                                                                                                           | V                | Iterate changed view IDs and use `by_id`. Targets and keys come from the concrete view.                                                                                                                                                                                                         |
| `telemetry/querylog.rs:95-139` `QueryRecord`                                                                                                                                                                                        | V                | Add `auth_view: Option<Arc<ViewIdent>>`, following the `rpz_identity: Option<Arc<str>>` pattern.                                                                                                                                                                                                |
| `telemetry/otlp.rs:66-137`                                                                                                                                                                                                          | V                | Add the attributes `nexora.zone.id`, `nexora.zone.view_id`, `nexora.zone.view`.                                                                                                                                                                                                                 |
| `control.rs:696-702` Hello                                                                                                                                                                                                          | —                | Add capabilities (section 4).                                                                                                                                                                                                                                                                   |
| `server/mod.rs:441-474`; caches `cache.rs:18-28`, `filter/decisions.rs`                                                                                                                                                             | —                | No key change (section 0). Add a test that authoritative answers never reach the cache or in-flight path.                                                                                                                                                                                       |
| `server/rewrite.rs:243-262` re-enters `handle_packet` with the same client                                                                                                                                                          | —                | Already keeps the source. Test only.                                                                                                                                                                                                                                                            |
| Client source: `server/proxy.rs:40-48, 131-147` (PROXY v2 from trusted CIDRs, normalised), `tcp.rs:51`, `doq.rs:109`, `doh.rs:290-342` (ignores `X-Forwarded-For`), `udp.rs:291` (raw, **not normalised**), ODoH (`server/odoh.rs`) | —                | The matcher canonicalises mapped addresses itself, as `acl.rs:83` does. With PROXY v2, the source is the resolved client, as for ACLs today (Q13). An ODoH target sees the proxy's address; this is documented, not changed.                                                                    |
| Recursor (`recursor/*`)                                                                                                                                                                                                             | —                | Does not consult `AuthSet`. See R-1.                                                                                                                                                                                                                                                            |

### Management (Go), schema, proto, GUI

| Path                                                                                                                                                                                                                                                                                  | Needs            | What changes                                                                                                                                                                                                                                                                                              |
| ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ---------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `migrations/00400_zones.sql:14` `name … UNIQUE`                                                                                                                                                                                                                                       | F                | Replace with a partial unique index `(name) WHERE view_of IS NULL` plus `UNIQUE (view_of, view_name)`. Detail below the table.                                                                                                                                                                            |
| `migrations/00200_policy_rewrites_tls.sql:16-19` (`policy_group_cidrs` PK)                                                                                                                                                                                                            | —                | Pattern to copy: `zone_view_cidrs(family_id, cidr, view_id, PRIMARY KEY (family_id, cidr))`. The primary key rejects equal prefixes under concurrency.                                                                                                                                                    |
| `00402_dnssec.sql` (`zone_dnssec`, `dnssec_keys`, `zone_signatures`, all keyed by `zone_id`)                                                                                                                                                                                          | V                | Already per view. Add a family-level algorithm check, DS summary and CDS policy (design a).                                                                                                                                                                                                               |
| `01302_zonemd.sql` columns on `zones`                                                                                                                                                                                                                                                 | V                | Already per view. ZONEMD generate/verify per concrete view.                                                                                                                                                                                                                                               |
| `01303_catalog_zones.sql:4, 11-13, 21`                                                                                                                                                                                                                                                | F                | Named views cannot be catalog members or catalog zones (Q10). `catzone/service.go:365` (`EXISTS name`) stays correct for families.                                                                                                                                                                        |
| `zone/model.go:43-76` `Zone`                                                                                                                                                                                                                                                          | V                | Add `ViewOf *uuid.UUID`, `ViewName`, `MatchCIDRs`, `State` (staged/active), `ConfigRevision`.                                                                                                                                                                                                             |
| `zone/service.go:97-103` `GetZoneByName`                                                                                                                                                                                                                                              | **F (critical)** | `QueryRow` takes the first row, so with views it silently picks an arbitrary view. Replace with `GetFamilyByName` (default row) and remove the name-based UPDATE path.                                                                                                                                    |
| `zone/service.go:106-121` `ListZones`                                                                                                                                                                                                                                                 | F                | Defaults only, with a view count.                                                                                                                                                                                                                                                                         |
| `zone/service.go:240, 332-442` `CreateZone(InTx)`                                                                                                                                                                                                                                     | F                | Root creation unchanged. Named views via the new `views.go` (clone, staging).                                                                                                                                                                                                                             |
| `zone/service.go:444-602` `UpdateZone`                                                                                                                                                                                                                                                | V/F              | Per view, except `engine_group_id` and family settings, which change atomically for the whole family under the default-row lock.                                                                                                                                                                          |
| `zone/service.go:629-666` `DeleteZone`                                                                                                                                                                                                                                                | F                | Default with named views: 409 unless an explicit cascade is requested. The `view_of` FK is `ON DELETE RESTRICT`.                                                                                                                                                                                          |
| `zone/service.go:669-715` `Mutate`/`MutateFenced`, `zone/build.go:37-250`, `zone/import.go:74`                                                                                                                                                                                        | V                | Already keyed by ID; `z.Name` is only the origin. Import must not touch matchers.                                                                                                                                                                                                                         |
| `snapshot/authzones.go:49-56` query                                                                                                                                                                                                                                                   | F, V             | Add the family columns. Order by `(family name, default first, view_name)`. The **inner JOIN `zone_images` and the `kind='primary' OR loaded` filter silently drop a view**; with views, that sends its clients to default. Emit an `UNAVAILABLE` view (SERVFAIL) instead, or fail the build. Never omit. |
| `snapshot/authzones.go:62-128`                                                                                                                                                                                                                                                        | V                | Set `zone_id`, `family_id`, `view_name`, `match_cidrs`, `config_revision`, `transfer_bind_keys` and the state. Blob `Name` stays informational.                                                                                                                                                           |
| `snapshot/snapshot.go:43` `Mutate`, `:196-203` per-group build                                                                                                                                                                                                                        | F                | Family edits stay one `snapshot.Mutate` transaction. Set `required_capabilities` on any group snapshot that holds a split family.                                                                                                                                                                         |
| `control/server.go:117-145` Hello / engine row update                                                                                                                                                                                                                                 | —                | Persist `capabilities` (section 4).                                                                                                                                                                                                                                                                       |
| `control/server.go:345-359` NOTIFY/UPDATE pass-through                                                                                                                                                                                                                                | —                | No change; the new proto fields travel through.                                                                                                                                                                                                                                                           |
| `control/hub.go:507-526` `offerTarget`                                                                                                                                                                                                                                                | —                | Delivery gate: never `s.offer` a snapshot whose `required_capabilities` the subscriber lacks.                                                                                                                                                                                                             |
| `control/instances.go:44-47` heartbeat                                                                                                                                                                                                                                                | —                | Record management instance capabilities, used for the homogeneity gate.                                                                                                                                                                                                                                   |
| `control/tsigkeys.go:79-81` `ZoneKeyNames`; `tsigkey/service.go:137` key-in-use                                                                                                                                                                                                       | V                | Include the new binding tables.                                                                                                                                                                                                                                                                           |
| `xfrin/scheduler.go:188-227` `NotifyTx` by name                                                                                                                                                                                                                                       | **V (critical)** | Design (c).                                                                                                                                                                                                                                                                                               |
| `xfrin/scheduler.go:106, 154`, `xfrin/refresh.go:62-131, 234-300`                                                                                                                                                                                                                     | V                | Already by ID. Add the binding-revision pin and kind check on completion. Outgoing source and TSIG per view (design d).                                                                                                                                                                                   |
| `dynupdate/apply.go:84-130` (`GetZoneByName`)                                                                                                                                                                                                                                         | **V (critical)** | Load by `zone_id` from the request. Recheck family, origin, matcher revision and source selection in the same `MutateFenced` transaction.                                                                                                                                                                 |
| `dnssec/sign.go:157-159` CDS/CDNSKEY                                                                                                                                                                                                                                                  | F                | Family CDS policy (Q2).                                                                                                                                                                                                                                                                                   |
| `dnssec/service.go:238-243` `ConfirmDS`, `dnssec/enable.go:48, 121`                                                                                                                                                                                                                   | V                | Already concrete. Add the family DS summary and an algorithm-consistency check.                                                                                                                                                                                                                           |
| `ai/rpzsuggest/inputs.go:288`, `ai/proposal/validate.go:257` (`select name from zones`)                                                                                                                                                                                               | O                | Duplicates are harmless; change to `DISTINCT` / `WHERE view_of IS NULL`.                                                                                                                                                                                                                                  |
| `cmd/nexora-mgmt/main.go:465` `OnNotify` wiring                                                                                                                                                                                                                                       | V                | Pass the event's view ID, key and revision to the scheduler.                                                                                                                                                                                                                                              |
| `api/openapi.yaml:4854-5170`; `api/zones.go:162-333`; `api/dnssec_zone.go:30-90`; `api/zonefile.go:9-17`; generated `api/gen.go` and `web/src/api/schema.d.ts`                                                                                                                        | F/V              | The existing endpoints are already by `zoneId` and stay concrete. Add `/zones/{id}/views…` (spec Interfaces), binding endpoints, family DS summary and query-log filter fields.                                                                                                                           |
| Query-log backends: `querylog/builtin.go:124`, `clickhouse.go:68, 101, 263`, `loki_logql.go:26-27`, `opensearch.go:83`, `deploy/kw/otelcol.yaml:20-24`, `deploy/kw/opensearch-querylog-template.json`, `deploy/kw/clickhouse.yaml`                                                    | V                | New attributes and filters. Old rows decode as unattributed.                                                                                                                                                                                                                                              |
| Proto `control.proto:43-49` Hello, `:81-113` ConfigSnapshot, `:477-495` AuthZone, `:510-523` NotifyReceived/UpdateRequest                                                                                                                                                             | V                | Section 4.                                                                                                                                                                                                                                                                                                |
| GUI: `web/src/app/router.tsx:59-62`, `ZoneDetailPage.tsx:76-93`, `ZonesPage.tsx`, `ZoneRecordsTab/TransfersTab/DnssecTab/ImportExportTab/ZoneZonemdCard.tsx`, `web/src/api/zones.ts`, `QueryLogPage.tsx`; e2e screens `18-zones`, `19-zone-security`, `40-zonemd`, `41-catalog-zones` | V                | Views tab and view selector. Every tab already uses a concrete ID. Add `?view=` deep links.                                                                                                                                                                                                               |

**Migration detail (replaces `00400_zones.sql:14`):**

- `CHECK ((view_of IS NULL) = (view_name IS NULL))`.
- A deferred constraint trigger enforces:
  - the view has the same `name` as its default;
  - the parent has `view_of IS NULL` (no nesting);
  - the same `engine_group_id` across the family;
  - `catalog_zone_id` is NULL on named views;
  - at most 31 named views per family;
  - at most 128 CIDRs per view;
  - the label matches `^[a-z0-9-]{1,63}$` and is not `default`.
- `cidr` CHECK rejects `::ffff:0:0/96` subnets.

## 2. The four review blockers

### (a) DNSSEC parent trust across views

**Recommended: independent keys per primary view (as the spec proposes), with the DS union published at a common parent.**

- Each signed view owns its KSK/ZSK, NSEC/NSEC3 chain, signature cache and rollover state. This is already true because everything is keyed by `zone_id` (`00402_dnssec.sql`, `dnssec/store.go:30-62`, `maintainer.go:89`). Key tags are never identity.
- **Common parent (external, or a non-split hosted parent):** the parent's DS RRset is the union of every signed view's "should be at parent" KSK digests. A validator accepts the chain if any DS matches a self-signed DNSKEY. RFC 6840 §5.11 says validators must not require every DS algorithm to be present.
  - To avoid problems with older strict validators, **require one DNSSEC algorithm across all signed views of a family**. This is a validation in `zone/views.go` and `dnssec/enable.go`.
  - Management provides a per-view DS export and a family summary: the desired union right now, plus each view's pending, active and retiring entries during rollovers. Each view's `ConfirmDS` (`service.go:238`) is acknowledged independently.
- **Split parent (a hosted family on each side):** management computes, for every CIDR cell, which parent view and which child view a client selects. It merges the two matchers' sorted boundary arrays (section 3), so the check is linear and exact. Each cell is classified:
  - OK: the parent view's DS covers the child view's KSK;
  - missing DS;
  - bogus: the child view is unsigned below a parent view with DS;
  - insecure but consistent.

  Activation is blocked for a hosted parent with bogus or missing cells. For an external parent, the status is "unknown until acknowledged" (spec).

- **CDS/CDNSKEY (`sign.go:157-159`):** today every view publishes CDS for its own pending KSK. A parent-side agent that polls CDS from one place would replace the parent DS set with one view's keys and break the others. Q2.
- **Validating resolvers:** each resolver's source address must map to exactly one view. A resolver with several egress addresses in different views, or a forwarder whose cache is shared between clients of different views, can combine the DNSKEY of one view with the RRSIG of another and get a bogus result. This goes in the documentation and in the GUI enable warning (spec S-6).

**Alternatives:**

- Opt-in family KSK with per-view ZSKs: one DS at the parent, rollovers at the parent coupled across views (Q1).
- Shared ZSK and KSK across views: rejected by the spec (shared private keys, signature reuse risk).
- Split parent only: not robust for multi-egress resolvers.

**Risks:**

- DS union size: 31 views × 2 KSKs during rollover × digest types can exceed registrar DS limits, which are often under 10 records, and pushes the DS response to TCP.
- An unsigned view below a secure parent is bogus.
- Union-CDS automation can race manual DS edits.

### (b) Authenticated transfer selection

**Recommended (S-8):** for AXFR, IXFR (TCP, DoT and UDP SOA-only) and TSIG-signed SOA queries at the family apex:

1. Verify TSIG first. This is already done first (`xfr.rs:117-121`).
2. Find the family by exact apex (`xfr.rs:50`).
3. If the verified key K has a **transfer binding** in this family (stored as `zone_view_transfer_bindings(family_id, tsig_key_id) UNIQUE`, delivered as `AuthZone.transfer_bind_keys`), the selected view is the bound view, which can be the default. Otherwise select by the normalised source with the ordinary matcher.
4. Apply **only** the selected view's `transfer_allow` and key requirement (`xfr.rs:129-145`). A failure is REFUSED or a TSIG error, and no other view is tried. Never fall back to unsigned access.
5. Pin `Arc<Zone>` for the stream (already done). IXFR history comes only from that view's `deltas`.

- **Validation for split families:** every view, default included, needs explicit peer CIDRs and a required TSIG key (spec S-8). A key may be bound to only one view per family. Binding a key that is also an UPDATE key of another view in the family is rejected.
- **Never selected by a binding:** ordinary queries, UPDATE and NOTIFY. `signed_query` (`dispatch.rs:338`) allows only `qtype==SOA && qname==apex`.

**Alternatives:**

- Source only: cannot replicate two views to one secondary address.
- TSIG only, ignoring source ACLs: weaker than the spec.
- Destination address (listener) per view: does not fit the shared VIPs on kw.

**Risks:**

- A leaked bound key exposes exactly one view, which is today's model.
- Operators must configure the external secondary with matching keys per view (BIND `match-clients { key … }`). This needs to be documented.
- Equal serials across views cannot mix deltas, because history is per `Zone`.

### (c) NOTIFY disambiguation

**Outgoing (primary views):**

- `after_apply` iterates the changed **view IDs** (`state.rs:170`) and sends one NOTIFY per target of that view, signed with that view's target key.
- **Family validation:** two views that notify the same `ip:port` must use different keys. Two unsigned NOTIFYs to one address from different views of a family are rejected, because the receiver could not tell them apart.

**Incoming (secondary views)** (`notify_in.rs:44-58`):

1. Verify TSIG.
2. Find the family by apex.
3. The candidates are the family's **secondary** views whose `primaries` contain `(client_ip, key)`, with an **exact** key match. In split families an unsigned NOTIFY matches only an endpoint configured without a key, and the configuration must keep that unambiguous.
4. Zero or more than one candidate gives REFUSED and wakes nothing. Exactly one forwards `NotifyReceived{zone, source, serial, zone_id, tsig_key, config_revision}`.
5. Query CIDRs are never used.

**Management** (`scheduler.go:188-227`): `SELECT … FROM zones WHERE id=$view AND kind='secondary' FOR UPDATE`, then:

- recheck that `name` equals the event zone;
- recheck that the family still contains the view;
- recheck that `config_revision` is still current;
- recheck that the endpoint `(addr, key)` is still bound to this view;
- only then call `RequestRefresh(view_id)`.

A legacy event without `zone_id` is accepted only if the family has no named views.

**Alternatives:**

- Refresh every sibling: rejected by the spec.
- Route NOTIFY by query CIDRs: rejected by the spec.

**Risk:** an upstream that sends unsigned NOTIFYs from one address for several views cannot be supported. Validation must reject that configuration up front rather than at runtime.

### (d) Atomic secondary lifecycle per view

- **Job pinning:** refresh is already per ID, with an advisory lock `zone_refresh:<id>` (`scheduler.go:154`). Work items also pin `(binding_revision, kind, view_of)`.
- **Stale completion:** `succeed`'s `Mutate` (`refresh.go:263`) rejects with `ErrConflict` unless:
  - `locked.Kind=='secondary'`;
  - the binding revision is unchanged;
  - the view still belongs to the family.

  Deletion already gives `NotFound`. IXFR serial conflicts are already handled (`refresh.go:274-276`).

- **Fallback and failover:** IXFR falls back to AXFR on the same endpoint `p` (`refresh.go:120-122`), and failover iterates only `z.Primaries` (`:76`). Both are already per view; keep them that way.
- **Outgoing source and TSIG:** add a per-endpoint `local_address` (`net.Dialer.LocalAddr` and `dns.Client.Dialer`) next to the existing per-endpoint `tsig_key_id`. Within a family, `(upstream addr, key, local_address)` must be unique across views. Transfers run from management pods (`refresh.go:180`), and on Kubernetes those are usually SNATed. Q4.
- **Serial, journal and expiry:** `zone_images`, `zone_journal` and `expires_at` are already per `zone_id`. An expired view sets `expired` (engine SERVFAIL, `answer.rs:80`); siblings are unaffected.
- **Publication atomicity:** a named secondary is created `staged`. The matcher does not include it, so its future clients still use default. It moves to `active` only after a successful bootstrap (`loaded=true`), in one `snapshot.Mutate` that publishes the matcher and the image together.
  - An active view is never omitted from snapshots. If its image is missing it is emitted as `UNAVAILABLE` (SERVFAIL), which fixes the `authzones.go:55-56` drop.
  - The engine builds the full candidate runtime before the swap, so an invalid family keeps the previous runtime.
- **Signed secondaries:** RRSIG, NSEC and NSEC3 are stored as transferred records and never re-signed. Optional per-view DS or trust-anchor validation runs before `succeed` publishes; a failure keeps the last good image until SOA or signature expiry. Conversion is one explicit `Mutate`, and kind changes bump the binding revision, so in-flight jobs fail stale.

**Risks:**

- `loaded` must never revert on an active view.
- A catalog consumer could create a member that collides with a family; consumers create defaults only (Q10).

### Other leakage risks found

- **R-1. Recursor CNAME chase into a split family.** A recursive answer whose chain enters a hosted split family is fetched over the network (from the engine's own egress address) and stored in the shared cache for every client. It is an isolation risk if the egress address selects an internal view (Q6).
- **R-2. CNAME hop skips the target ACL.** `answer.rs:122` crosses into another hosted zone without that zone's allow-query check. This exists today and becomes cross-view relevant (Q7).
- **R-3. Old management instance during a rolling upgrade.** An old instance runs `GetZoneByName` with `QueryRow` and gets the first row, so an UPDATE could hit the wrong view. Activation must require every live management instance to advertise the capability (section 4).

## 3. Matcher design and benchmark method

**Structure:** one `ViewMatcher` per split family, none for default-only families. Each address family has a disjoint, sorted range table, in the same style as `acl.rs` (`merged` and `covered`, `acl.rs:17-32`):

```rust
struct RangeTable<T> { starts: Box<[T]>, view: Box<[u8]> } // starts[0] == 0; view 0 = default
fn select(&self, a: T) -> u8 { self.view[self.starts.partition_point(|&s| s <= a) - 1] }
```

- **Build** (in `Runtime::build`, off the query path): take all `(start, end, view, len)` prefixes. Sort by `(start asc, len asc)`. Sweep with a stack of open prefixes; each segment gets the innermost prefix's view, and gaps go to view 0. Merge adjacent segments with the same view. O(n log n).
- **Size limits:** at most 31 × 128 = 3,968 prefixes per family, so at most 7,937 boundaries. That is about 40 KB for IPv4 (`u32` + `u8`) and about 135 KB for IPv6 (`u128` + `u8`) per family in the worst case. The lookup is at most 13 comparisons, with no allocation and no lock.
- **Canonicalisation:** `IpAddr::V6` with `to_ipv4_mapped()` uses the IPv4 table (as `acl.rs:83` and `filter.rs:284` do). IPv4-mapped CIDRs are rejected at management and engine validation.
- **Why not the policy-group matcher** (`filter.rs:249-311`, one hash map per prefix length, longest first): with views it costs up to 33 hash probes for IPv4 and 129 for IPv6, versus at most 13 comparisons.
- **Fit with `acl.rs`:** same idioms, but kept in a new module (`authoritative/viewmatch.rs`) so `acl.rs` and its hot path are untouched.
- **Default-only cost:** `Family.default` is held inline, so the default-only path costs one extra `Option` test.
- **Management side:** a Go twin (`zone/viewmatch.go`) is used for preview and UPDATE rechecks. Shared JSON test vectors (e.g. `engine/tests/data/viewmatch_vectors.json`) keep the two implementations identical.

**Benchmarks** (no `engine/benches`; the repository uses `engine/examples/*_bench.rs` with JSON output and `bench/cmd/perfgate`):

1. **Microbenchmark, `engine/examples/authview_bench.rs`** (modelled on `filter_bench.rs`). It measures median ns per query over several rounds for `find_for_query + select + respond`. The configurations are:
   - default-only;
   - 2 views;
   - 32 views × 128 CIDRs, IPv4 and IPv6 run separately, with nested and overlapping prefixes and random plus worst-depth clients.

   It reports the `head(32×128)/head(default)` ratio. Add a `perfgate authview-compare --max-regress 0.05` step, interleaved for 9 rounds like `perf-gate.yml:125-138`.

2. **Throughput:** extend `perfgate run` (`bench/cmd/perfgate/main.go:350-420`; its snapshot has no hosted zones today) with `--auth-views N --auth-cidrs M`. It writes an NZF blob into the blob directory and runs dnsperf over hosted names from `127.0.0.1` / `::1`, with CIDR sets built so the source hits the deepest region. Compare the same head binary with a default-only and a 32×128 snapshot, interleaved for 9 rounds, median ratio, `--max-drop 0.05`. Base-vs-head default-only is still covered by the existing gate.
3. **Zero allocations:** a new `engine/tests/auth_view_alloc.rs` uses the counting allocator from `engine/tests/hot_path_alloc.rs:1-36` around `handle_packet` for split-family queries: both views, IPv4, IPv6, mapped addresses, CNAME hop into another family, DS at the parent.
4. **Noise:** `perf-gate.yml:105-107` records that the 5% gate is not yet shown to be above A/A noise (−2.5% to +8.8% on the dev pod). Run A/A calibration (`workflow_dispatch`) first (Q9).

## 4. Numbering, rolling upgrade and capabilities

**What is in use on main:**

- Proto ranges: M3 100s, M4 200s, M2 300s, M5 500s, categories 600s, M6 700s, M7 800s, M8 900s, M11 1200 (`Stats.recursor_cache`). Nothing at 1300 or above, on any branch.
- Migrations: the latest is `01307_filter_category_mode.sql`. The 013xx block is used by failover and the M8 wave. 011xx is reserved by M10 (`nexora-m10-querylog-backends.md:157`).

**Proposed reservation for split DNS: proto 1400–1499 and migrations 01400–01499.** Register it in `docs/architecture.md:476-519` and recheck main at the start of each task.

- Hello: `repeated string capabilities = 1400;` (value `"split_dns.v1"`).
- ConfigSnapshot: `repeated string required_capabilities = 1400;`. New engines reject a snapshot that requires a capability they don't know.
- AuthZone:
  - `zone_id = 1400`, `family_id = 1401`, `view_name = 1402`;
  - `repeated string match_cidrs = 1403`, `uint64 config_revision = 1404`;
  - `repeated string transfer_bind_keys = 1405`, `AuthViewState state = 1406`;
  - `AuthViewState` is a new enum: UNSPECIFIED (= active), ACTIVE, UNAVAILABLE.
- NotifyReceived: `zone_id = 1400`, `tsig_key = 1401`, `config_revision = 1402`.
- UpdateRequest: `zone_id = 1400`, `config_revision = 1401`.
- Migrations: `01400_zone_views.sql` (family columns, indexes, trigger, CIDR table, Down refuses while named views exist), `01401_fleet_capabilities.sql` (`engines.capabilities`, `instances.capabilities`), `01402_zone_view_bindings.sql` (transfer, NOTIFY and upstream bindings, binding revision, endpoint `local_address`), `01403_dnssec_family.sql` (only if family DS/CDS state needs storage).

**Rolling upgrade:**

1. **New management first.** The migration is additive and behaviour is unchanged. Management always sets `zone_id` (old engines ignore it) and never sets `required_capabilities` while no split family exists.
2. **New engines.** Hello carries the capabilities, which are stored on the engine row. Unknown or disconnected engines count as lacking them.
3. **Activation** of a named view, or of any change that makes a family split, runs in one transaction. It refuses with 409 `split_dns_incompatible` and the offending IDs if any of these lacks `split_dns.v1`:
   - a non-deleted, non-revoked engine in the family's group (every group when `engine_group_id IS NULL`);
   - a management instance with a recent heartbeat.
4. **Delivery gate** at `hub.go:507`: never offer a snapshot whose `required_capabilities` the subscriber lacks. This covers new enrolments of old binaries.
5. **Defence in depth:** named views travel in the same `auth_zones` list with the same `name`. An old engine therefore rejects the whole snapshot (`loader.rs:56`, "listed twice"); it fails closed and never serves private records as default. A binary downgrade with a persisted split snapshot is rejected the same way, so the deployment preflight blocks it.

## 5. Revised work units (one owner per file; API schema/generated code and the snapshot builder have one writer at a time)

| Unit | Plan task | Owns                                                                                                                                                                                                                                                                                    | Depends on                                         |
| ---- | --------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | -------------------------------------------------- |
| U0   | 1         | `docs/architecture.md` (number registration and view contract), spec/plan edits, this note                                                                                                                                                                                              | —                                                  |
| U1   | 3a        | `control.proto`, `gen/go/nexora/control/v1/*`, `mgmt/internal/control/contract_split_dns_test.go`                                                                                                                                                                                       | U0                                                 |
| U2   | 2a        | `migrations/01400_zone_views.sql`, `zone/model.go`, `zone/viewmatch.go`, store migration tests                                                                                                                                                                                          | U0                                                 |
| U3   | 6a        | `engine/src/authoritative/viewmatch.rs` + tests, `engine/examples/authview_bench.rs`, shared vector JSON                                                                                                                                                                                | U0 (start now: benchmark before committing limits) |
| U4   | 3b        | `engine/src/control.rs`, `control/server.go`, `control/hub.go`, `control/instances.go`, `fleet/engines.go`, `migrations/01401_*`                                                                                                                                                        | U1                                                 |
| U5   | 2b        | `zone/{service,views,validate,errors,import,loadtx}.go`, `catzone/service.go`, `tsigkey/service.go`, `ai/rpzsuggest/inputs.go`, `ai/proposal/validate.go`, `migrations/01402_*`                                                                                                         | U2                                                 |
| U6   | 5-engine  | `authoritative/{set,loader,zone,state}.rs`, `runtime.rs`, `snapshot.rs`, `telemetry/metrics.rs`                                                                                                                                                                                         | U1, U3                                             |
| U7   | 5-mgmt    | `snapshot/authzones.go` + tests, `snapshot/snapshot.go` (**sole snapshot writer for the whole project; later changes queue here**)                                                                                                                                                      | U1, U2, U5                                         |
| U8   | 6         | `authoritative/{dispatch,answer,lookup}.rs` + tests, `telemetry/querylog.rs`, `engine/tests/auth_view_alloc.rs`, `engine/tests/authoritative_*` additions                                                                                                                               | U6                                                 |
| U9   | 4         | `mgmt/api/openapi.yaml`, `api/gen.go`, `web/src/api/schema.d.ts`, `api/{zones,zone_views,zonefile,dnssec_zone,querylog_resolve}.go`, `auth/permissions.go`. **Sole API writer**, run in phases: 9a views CRUD/preview, 9b bindings and secondary, 9c DNSSEC family, 9d query-log fields | U5 (9a); U12, U13, U10 (later phases)              |
| U11  | 7-engine  | `authoritative/{xfr,update,notify_in,notify_out}.rs` + tests                                                                                                                                                                                                                            | U6, U8 (dispatch merged)                           |
| U12  | 7-mgmt    | `dynupdate/apply.go`, `control/tsigkeys.go`, `cmd/nexora-mgmt/main.go` (OnNotify wiring)                                                                                                                                                                                                | U5, U11                                            |
| U13  | 14        | `xfrin/{scheduler,refresh,ixfr}.go` + tests (NOTIFY routing, pins, `local_address`, trust validation)                                                                                                                                                                                   | U5, U11                                            |
| U14  | 13        | `dnssec/*`, `migrations/01403_*`                                                                                                                                                                                                                                                        | U5, U7                                             |
| U10  | 8         | `telemetry/otlp.rs`, `mgmt/internal/querylog/*`, `deploy/kw/{otelcol.yaml,opensearch-querylog-template.json,clickhouse.yaml}`                                                                                                                                                           | U8                                                 |
| U19  | 6-perf    | `bench/cmd/perfgate/*`, `.github/workflows/perf-gate.yml`                                                                                                                                                                                                                               | U8                                                 |
| U15  | 9         | `web/src/pages/Zone*.tsx`, new `ZoneViewsTab.tsx`, `web/src/api/zones.ts`, `QueryLogPage.tsx`, `web/e2e/screens/split-dns-views.spec.ts`                                                                                                                                                | U9 (all phases)                                    |
| U16  | 10        | `e2e/split_dns_*_test.go`, new `e2e/harness/splitdns.go` (uses existing `netlab.go`, `named.go`, `hierarchy.go`)                                                                                                                                                                        | U11–U14                                            |
| U17  | 11        | `docs/operations.md`, `docs/architecture.md` (after U0), `deploy/kw/README.md`, `web/src/help/topics/zones.md`, `scripts/kw-deploy.sh`                                                                                                                                                  | U16                                                |
| U18  | 12        | `e2e/kw_split_dns_test.go`, `scripts/kw-acceptance.sh`, `.procoder/notes/` evidence                                                                                                                                                                                                     | U17                                                |

**Parallel waves:**

1. U1 ∥ U2 ∥ U3.
2. U4 ∥ U5 ∥ U6.
3. U7 ∥ U8 ∥ U9a.
4. U11, then U12 ∥ U13 ∥ U14 ∥ U10 ∥ U19, with U9b/c/d serialised behind them.
5. U15 ∥ U16.
6. U17, then U18.

`docs/architecture.md` has two sequential writers (U0, then U17). Plan Tasks 2–14 map onto these units unchanged in scope; Tasks 3, 5, 6 and 7 are split into engine and management units.

## Owner questions

- **Q1. DNSSEC key model.**
  - (A) Independent keys per view, DS union at a common parent, one algorithm per family. Recommended; it matches the spec.
  - (B) Opt-in family KSK with per-view ZSKs: one DS, rollovers coupled across views.
  - (C) A cap on signed views per family (e.g. 4) to respect registrar DS limits.
  - Recommendation: A, plus a GUI warning showing the DS count.
- **Q2. CDS/CDNSKEY in signed split families.**
  - (A) Every view publishes the family union. Recommended.
  - (B) Suppress CDS/CDNSKEY in split families.
  - (C) Per view, as today. This breaks parent-side automation.
- **Q3. Mixed signed and unsigned families below a secure parent.**
  - (A) Allowed only with a hosted split parent proven insecure for those CIDRs, or with a recorded operator acknowledgement for an external parent. Recommended.
  - (B) Forbidden in the first release.
- **Q4. Selecting the upstream view for secondary views.** Transfers leave from management pods, which are SNATed on kw.
  - (A) Per-view TSIG is required for split upstreams, and source binding is optional with a NAT acknowledgement. Recommended.
  - (B) Source binding is treated as equal to TSIG.
- **Q6. Recursion that chases into a split family (R-1).**
  - (A) Don't cache those answers, and answer the in-family tail through the authoritative stage with the client's source. Recommended.
  - (B) Document only.
- **Q7. CNAME hop into another hosted family (R-2).**
  - (A) Apply the reselected view's allow-query and stop the chain on denial. Recommended; this changes current behaviour.
  - (B) Keep current behaviour.
- **Q8. Memory budget.** The engine has no authoritative memory budget today, and S-12 claims accounting for every image.
  - (A) Management sums the stored `raw_size` of images and journals (`build.go:514`) plus the matcher size per group, and rejects publication over budget; the engine double-checks. Recommended.
  - (B) Matchers and count limits only.
- **Q9. Which benchmark decides the ≤5% criterion.**
  - (A) The microbenchmark ratio is the gate; dnsperf is informational until A/A calibration shows noise below 5%. Recommended.
  - (B) dnsperf only.
- **Q10. Catalog zones.**
  - (A) Named views cannot be catalog members or catalog zones, and consumers create defaults only. Recommended; RFC 9432 allows one member per name.
  - (B) A view-aware catalog extension. Non-standard.
- **Q11. Number reservation.** Confirm proto 1400–1499 and migrations 01400–01499, or choose another free block.
- **Q13. Source behind a proxy.**
  - (A) For DoT/DoH behind a trusted PROXY v2, use the resolved client, as ACLs already do. Recommended.
  - (B) Use the raw TCP peer only.

  For ODoH, the target only ever sees the oblivious proxy; this will be documented.

### Critical files for implementation

- `/Users/pascal/Development/nexora/engine/src/authoritative/set.rs`
- `/Users/pascal/Development/nexora/engine/src/authoritative/loader.rs`
- `/Users/pascal/Development/nexora/engine/src/authoritative/dispatch.rs`
- `/Users/pascal/Development/nexora/mgmt/internal/snapshot/authzones.go`
- `/Users/pascal/Development/nexora/proto/nexora/control/v1/control.proto`
