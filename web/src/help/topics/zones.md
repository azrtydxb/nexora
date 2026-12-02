<!-- operations: Key storage -->

# Authoritative zones

Nexora serves authoritative zones: primary zones edited here or through dynamic updates, and
secondary zones transferred from their primaries. Queries for hosted names are answered from the
zone, never forwarded, and are checked against the zone's query access (see Access control). A zone
applies to every engine group or to one, chosen with its Engine group field.

## Records

A primary zone starts with its SOA (primary name server and responsible mailbox) and apex NS
records. Records are edited on the zone's Records tab. Owner names are written relative to the zone
(`@` for the apex, `www` for `www.example.com.`) or absolute with a trailing dot, and the data uses
zone-file presentation format; the editor shows the format for each record type and checks the value
before saving, and the server checks it again. New records start with the zone's default TTL (3600
seconds unless you set another).

Every change increases the SOA serial, publishes a new configuration version and sends NOTIFY to
the zone's notify targets. When two people edit the same record, the second save is refused and the
editor shows the current value so nothing is overwritten silently. Records of a secondary zone come
from its primaries and cannot be edited.

## Transfers

Outgoing transfers (AXFR, and IXFR when the history allows it) are allowed only from the zone's
allowed transfer networks; an empty list refuses every transfer. Selecting a transfer TSIG key also
requires every request to be signed with that key. Notify targets are sent a NOTIFY whenever the zone
changes, so secondaries fetch the change at once instead of waiting for their refresh timer.

A secondary zone checks the SOA serial of its primaries on the zone's SOA refresh timer, and at once
when a primary sends NOTIFY; NOTIFY from any other address is ignored. It transfers with IXFR when it
can and falls back to AXFR. The Transfers tab shows the last and next refresh, the last error and when
the zone expires, and Refresh now checks the primaries immediately. Query access and transfer access
are separate lists.

## TSIG

TSIG keys are shared secrets that sign zone transfers, NOTIFY messages and dynamic updates. A key
has a name, an HMAC algorithm (hmac-sha256 by default, hmac-sha384 or hmac-sha512) and a base64
secret of 16 to 64 bytes; leave the secret empty to generate one. The peer must configure the same
name, algorithm and secret. The secret is shown once, when the key is created, together with a BIND
configuration snippet; it cannot be retrieved later.

TSIG secrets and DNSSEC private keys are never stored in plaintext, so they need key storage: a
key-encryption key file (`NEXORA_KEK_FILE`) or a PKCS#11 token. Without either, Nexora refuses TSIG
keys, RPZ TSIG secrets and DNSSEC signing. Every management instance needs the same key-encryption
key, and losing it makes the sealed secrets unreadable, so back it up separately from the database.
A key still referenced by a zone cannot be deleted.

## Dynamic updates

RFC 2136 dynamic updates change the records of a primary zone. An update is accepted only when it is
signed with one of the zone's update TSIG keys; with no key selected, every update is refused. The
allowed update sources narrow this further to the listed networks; empty allows any source, but the
TSIG signature is still required. Accepted updates increase the serial and notify secondaries like an
edit in the GUI.

## Zone files

A primary zone can be imported from a zone file in BIND master-file format, pasted or opened from a
file. Importing replaces every record and the SOA fields of the zone in one change, and adopts the
file's SOA serial when it is newer than the zone's. `$INCLUDE` and `$GENERATE` are refused, and a file
may hold at most 1,000,000 records. When lines are invalid, nothing is imported and the problems are
listed with their line numbers.

Export downloads the zone as a BIND master file with its SOA and every record, for backups or for
moving a zone to another server.

## ZONEMD

Primary zones can generate an RFC 8976 SHA-384 SIMPLE digest on every rebuild, including signed zones. Generation starts off. Secondary verification defaults to **If present**: missing digests are allowed but bad digests are rejected. **Required** also rejects a missing digest; **Off** skips verification. Failures retain the last good copy, subject to normal expiry. The status and error describe the last check; **Not checked** is not success. ZONEMD checks zone integrity, not publisher identity or DNSSEC trust.

## Catalog zones

Under Zones, open **Catalog zones** to create a producer or consumer. Producers require transfer CIDRs and can use an existing TSIG key. Assign member zones from their detail pages. Consumers require a primary address and optionally a TSIG key. Use the catalog's Zone transfer settings link for additional primaries, NOTIFY destinations and transfer configuration.

The members table shows configured members and clashes; a clash does not replace an unrelated existing zone. Broken catalogs retain their last good reconciliation. An empty catalog deletes every member zone this catalog created. Deleting a consumer catalog itself instead preserves its member zones as ordinary secondaries. Consumer-managed zones reject manual edits.

## Split DNS (views)

A zone can give different answers to different clients. Each answer set is a **view**.

- The **default** view serves every client that no other view claims. It is not public by itself. Who can reach it still depends on listening addresses, firewalls, delegation and query access rules.
- A **named view** (for example `internal`) lists the client networks it serves, as CIDRs such as `192.168.10.0/24` or `fd20::/48`. A client gets the named view whose network matches it most specifically. Otherwise the client gets the default.
- Each view has its own records, SOA, serial and DNSSEC keys. A view never inherits a record from another view. To start from the default's records, choose **Clone default records** when you create the view. After that the two views are independent.

Steps:

1. Open the zone and choose the **Views** tab.
2. Choose **New view**, enter a label (lowercase letters, digits and hyphens, up to 63 characters, not `default`) and its client networks. Up to 128 networks per view and 32 views per zone, including the default.
3. Use **Preview source** to enter a client address. It shows which view serves that address and whether the view's query access rule admits it. It does not simulate the full resolution.
4. Edit the view's records in the Records tab. The selected view is shown there.
5. **Activate** the view when it is ready. Until then its clients keep getting the default.

Before you enable a split zone:

- A client behind a shared recursive resolver, NAT or proxy appears with the resolver's address. Its view is chosen by that address. Clients are not identified by EDNS Client Subnet or by HTTP headers.
- The default view is served to every unmatched client. Do not put private answers in the default.
- A view that is expired or unavailable answers SERVFAIL for its clients. It does not fall back to the default.
- Activation is refused while an engine or management instance has not been upgraded to split DNS. The message lists the blockers.

Deleting a view moves its clients to the next matching view or to the default. Deleting a zone that has views needs an explicit cascade.

Secondary views are copied from their own upstream. Each one needs its own upstream and transfer key. Signed views each have their own keys. The DS records to publish at the parent are listed in the zone's DNSSEC tab, and the list warns when it is long.
