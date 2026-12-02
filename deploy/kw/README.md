# Nexora on kw

Namespace `nexora` on the kw cluster (context `kw`). Nexora itself is the Helm release `nexora` from
`deploy/helm/nexora`. The default topology is the **paired four-engine** layout (`values-kw.yaml` plus
`values-pairs.yaml`; owner decision of 2026-12-01: kw stays on four engines). Two engines, one per DNS
address (`values-kw.yaml` alone), is an explicit opt-in with `--two-engine`. Supporting services (CNPG,
OpenSearch, ClickHouse, collector, block list, BIND primary) are plain manifests here. The guarded workflow
upgrades an existing healthy kw installation; it refuses fresh installs and legacy resource adoption.
The live release is the four-engine paired topology; the two-engine switch is cancelled. Strict acceptance passed for that topology; forced member-failure testing remains outstanding. Live evidence is recorded
in `.procoder/notes/kw-rollout-integration.md`. Use:

```sh
scripts/kw-preflight.sh --topology paired
scripts/kw-deploy.sh [--two-engine] [--tag sha-<HEAD-7>] [--skip-build]
scripts/kw-acceptance.sh [--two-engine] [run pattern]
```

**Topology.** The default is the paired layout: `values-pairs.yaml`, c and d on `master-11`, failover pairs
and `OnDelete` DaemonSets, rolled one member per serial stage. `--two-engine` selects two engines, one per DNS address, each pinned to the control-plane node that
announces its address: `nexora-engine-a` on `master-12` behind `nexora-dns` (192.168.10.136), and
`nexora-engine-b` on `master-13` behind `nexora-dns-2` (192.168.10.139). Both DaemonSets use RollingUpdate
with `maxSurge: 1` and `maxUnavailable: 0`, so an update starts the new engine beside the old one.

**Two-engine rollout (`--two-engine`).** After the source and image build, the support phase verifies the secrets, the stores
and the DNS certificate SANs for both addresses (rendered from `values-kw.yaml` alone). Then, under one retained
`nexora-deploy-lock`, with DNS probed against `.136` and `.139` every second from `nexora-dev/toolbox` for the
whole run, the release changes in one guarded step:

```sh
helm --kube-context kw upgrade nexora deploy/helm/nexora -n nexora -f deploy/kw/values-kw.yaml \
  --set-string image.tag=sha-<HEAD-7> --api-versions monitoring.coreos.com/v1 \
  --api-versions postgresql.cnpg.io/v1 --wait --timeout 15m
```

Then `kubectl rollout status` for both engine DaemonSets and `nexora-mgmt`, the health gates (persisted engine
identities, management, direct and VIP DNS), and bootstrap. A failed Helm step, a failed gate, or any DNS query
lost during the run rolls the release back with `helm rollback nexora <revision>` to the revision deployed before
the run (waited on with `--wait=legacy`), prints the DNS probe counts and exits non-zero. As in the paired
workflow, the lock is retained after a failure; release it only after diagnosis (see below). Before the
rollback it reports a secret-safe `nexora-mgmt` diagnosis (pod and init container states, the last 20 `migrate`
log lines, Deployment conditions). After it, every `OnDelete` engine pod that no longer matches its DaemonSet
template is recreated one at a time (Ready and VIP probes between pods), and each VIP Service must have a ready
endpoint on the node holding its `cilium-l2announce-nexora-<service>` lease; otherwise the run exits non-zero with
`VIPS MAY BE DOWN`. The same lease check is part of every health gate.

**Four-to-two transition (cancelled for kw by the 2026-12-01 owner decision; kept for reference).** Running `kw-deploy.sh --two-engine` on the paired release. Helm removes the
c and d DaemonSets and the two pair PodDisruptionBudgets (the chart carries no `helm.sh/resource-policy` or hook
on them), switches both Services' selectors from `nexora.io/failover-pair` to `nexora.io/engine-instance`, and
surge-rolls a and b. The operator must know:

- Helm does not delete the hostPath state of c and d (`/var/lib/nexora/nexora-engine-c` and
  `/var/lib/nexora/nexora-engine-d` on `master-11`). Remove those directories by hand only after the
  two-engine release is accepted.
- The management plane keeps the c and d engine records, now disconnected. Two-engine acceptance does not
  reject disconnected records; it rejects only unexpected connected engines. Set `NEXORA_KW_EXPECTED_ENGINES`
  to the two engines that remain.
- A rollback to the paired revision restores `OnDelete` DaemonSets with the paired image tag. Pods of the failed
  upgrade keep running until replaced, and they lack the failover-pair label the VIP Services select, so kw-rollout
  recreates them itself after the rollback (see above) instead of leaving that to the operator.

**Acceptance.** `scripts/kw-acceptance.sh` expects four scheduled engines; `--two-engine` expects two. The e2e
topology test derives its node and address expectations from the scheduled count.

`kw-deploy.sh` builds and pushes `nexora-engine` and `nexora-mgmt` from a clean worktree of HEAD
(`scripts/build-image.sh`, which stamps the tag into both binaries), applies the manifests here
(including the ClickHouse schema and its separate reader/writer credentials),
requires the existing CA, key-encryption key, demo TSIG key and DNS TLS secrets, removes the label
`nexora.io/engine-group` of the former engine group `edge-b` from `worker-24` and `worker-25`, and
upgrades the release in serial stages. One non-expiring `nexora-deploy-lock` ConfigMap covers
supporting manifests, Helm stages and bootstrap. Shell phases verify the same owner through a
private local Unix socket before every Kubernetes/API call. In the paired workflow (the default), each stage permits only one full
engine workload name to roll; the final state is `OnDelete` for all four. Migration creates c/d,
labels existing a/b pods with UID/resourceVersion preconditions, verifies candidate membership,
and switches both VIP selectors before replacing an old member. Health gates bind persistent
UUIDs independently of management node names and require current configuration, verified endpoints,
image/readiness and direct/VIP DNS. Per-transport DNS evidence is printed throughout the rollout.
Migrations still run in management pods' `migrate` init container.

Failures and interruption retain the lock; there is **no expiry or automatic takeover**. Inspect
Helm status/history, controller strategies, pods, public engine IDs and EndpointSlices before
manual recovery. A local cancellation does not prove the API server stopped applying Helm changes.
Do not clear ownership until the former process and remote mutations are quiescent. Mixed selectors
or partial controller sets are rejected rather than automatically repaired. Never use raw Helm
upgrades to bypass this workflow. `scripts/kw-preflight.sh --topology paired` (or `two-engine`) verifies the
named topology without production writes; the helper binary runs only in `nexora-dev/toolbox`.

**Releasing a retained lock.** Only after the run is known to be dead, in this order:

1. Inspect: `kubectl --context kw -n nexora get configmap nexora-deploy-lock -o yaml`. `data.owner` is the token,
   `data.acquiredAt` the start time and `data.stage` the last phase or stage the run entered (advisory;
   empty on locks written by older versions). Also check Helm history/status, controller strategies, pods
   and EndpointSlices.
2. Confirm no process is running: no `kw-rollout deploy` or `scripts/kw-deploy.sh` on any operator machine
   or CI runner, and no `helm` operation pending (`helm --kube-context kw -n nexora status nexora` is not
   `pending-*`). A client timeout is not proof: the API server may still be applying changes.
3. Confirm the failed stage from `data.stage` and the failed run's output, and that the fleet is healthy or
   that you accept re-running from that stage (`scripts/kw-preflight.sh`).
4. Release: `scripts/kw-release-lock.sh --owner <data.owner>` shows the lock and refuses; add `--confirm`
   to release it. The owner must equal the current one, so a lock re-acquired meanwhile cannot be
   released by mistake; the update fails if the ConfigMap changed since it was read, and never deletes it.
   It refuses when no lock is held. Never clear `data.owner` by hand.

Before a release that adds migrations, take a dump of the database into the dev pod and check it
restores (`pg_restore -l`, or a scratch PostgreSQL in the pod):

```sh
kubectl --context kw -n nexora get secret nexora-db-app -o jsonpath='{.data.uri}' | base64 -d |
  kubectl --context kw -n nexora-dev exec -i deploy/toolbox -c toolbox -- sh -c \
  'umask 077; mkdir -p /work/kw-backup; u=$(cat); pg_dump -Fc -f /work/kw-backup/nexora-$(date +%Y%m%d%H%M).dump "$u"'
```

`scripts/kw-acceptance.sh [--two-engine] [run pattern]` copies the Nexora CA (verifies the DNS TLS certificate), the
cluster CA (verifies the ingress; the pod does not trust it) and the admin password into the dev pod
(`/work/kw-ca.crt`, `/work/kw-cluster-ca.crt`, `/work/kw-admin-password`) and the ClickHouse reader
password (`/work/kw-clickhouse-password`) into the dev pod, and runs `TestKwSmoke`, `TestKwSmokeM4`,
`TestKwFullProduct`, `TestKwSmokeAI`, `TestKwFilterCategories` (`./e2e`) and `TestKwQueryLogBackends`
(`./mgmt/internal/querylog/e2e`, which may import the internal adapters) one package at a time
(default pattern `TestKwSmoke|TestKwFullProduct|TestKwFilterCategories|TestKwSmokeAI|TestKwQueryLogBackends`) in the
dev pod with the whole environment set, including `NEXORA_KW_OPENSEARCH_URL`,
`NEXORA_KW_CLICKHOUSE_URL`, `NEXORA_KW_CLICKHOUSE_PASSWORD_FILE` and `NEXORA_KW_LOKI_URL`.

`TestKwSmokeM4` creates a primary zone `smoke-<unix time>.nexora-smoke.test.`, checks the
authoritative answer (AA), an AXFR over the TCP LoadBalancer and online signing (RRSIG after
`PUT /zones/{id}/dnssec`), and deletes the zone.

`TestKwFullProduct` requires the scheduled engines in group `default`: four by default (`master-12`,
`master-13`, `c-master-11` and `d-master-11`), two with `--two-engine` (`master-12`, `master-13`). Each VIP's sampled query-log identities must belong only to its
own pair. With Local traffic policy, finite queries may hit only the announcing node: the acceptance
script therefore separately verifies both actual pair EndpointSlices, all five transport mappings,
and direct DNS to every pod. It also checks certificate rotation behind `NEXORA_KW_ENGINE_ADDR` while it
keeps answering `www.nexora-demo.kw.` every 50 ms without a failure; and the fleet metrics and alert
rules in Prometheus (`NEXORA_KW_PROMETHEUS_URL`, default `http://kps-prometheus.monitoring.svc:9090`).
It changes no configuration clients see and never pauses rollouts. kw no longer proves
engine-group-scoped configuration or canary rollouts live (they ran on the engine group `edge-b`,
removed 2026-09-14); the local e2e tests `TestEngineGroupScopedConfig`,
`TestFleetRolloutAndPartition`, `TestCanaryRolloutHaltsOnFailure` and `TestFleetAPI` do.

The smoke test creates and removes a policy group `kw-smoke-client`, rewrites under
`nexora-smoke.test` and the RPZ zone `rpz.kwsmoke.nexora.`. Its M3 subtests check DNSSEC validation
of forwarded answers (`dnssec-forwarded`: AD for `www.iana.org`/`cloudflare.com`, SERVFAIL for
`dnssec-failed.org`), `recursion` (skipped on kw, see "Known limits"), the root trust anchor on every
engine, RPZ (`example.net` NXDOMAIN from `rpz.kw.nexora.`) and the engine M3 metrics
(`NEXORA_KW_ENGINE_METRICS_URL`, default `http://nexora-engine-metrics.nexora.svc.cluster.local:9153/metrics`).
Manual checks: `delv @192.168.10.136 dnssec-failed.org` fails (bogus, SERVFAIL, EDE 9) and
`dig @192.168.10.136 +dnssec cloudflare.com` has the `ad` flag.

| File                                | Objects                                                                                                                                                                                                            |
| ----------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `namespace.yaml`                    | Namespace `nexora`                                                                                                                                                                                                 |
| `opensearch.yaml`                   | StatefulSet/Service `opensearch` (query-log backend)                                                                                                                                                               |
| `opensearch-querylog-template.json` | Index template `nexora-querylog`: 0 replicas for new daily indices (one node cannot place them); `kw-deploy.sh` PUTs it after the OpenSearch rollout                                                               |
| `clickhouse.yaml`                   | ConfigMap `clickhouse-config`, StatefulSet/Service `clickhouse` (ClickHouse query-log backend, users `nexora_writer`/`nexora_reader`)                                                                              |
| `cnpg-cluster.yaml`                 | CNPG Cluster `nexora-db` (app secret `nexora-db-app`, key `uri`)                                                                                                                                                   |
| `otelcol.yaml`                      | `nexora-otelcol`: logs to OpenSearch, ClickHouse and Loki, traces to `jaeger.observability.svc:4317`                                                                                                               |
| `blocklist.yaml`                    | `nexora-blocklist`: static block list for the smoke test                                                                                                                                                           |
| `values-kw.yaml`                    | Helm release `nexora` (`deploy/helm/nexora`): `nexora-mgmt` (2 replicas), DaemonSets `nexora-engine-a` and `nexora-engine-b`, DNS LoadBalancers, gRPC LoadBalancer, TLS Ingress, ServiceMonitor and PrometheusRule |
| `values-pairs.yaml`                 | Paired overlay (the default topology): four engines, two VIP pairs, isolated c/d state, frozen controllers                                                                                                         |
| `bind-primary.yaml`                 | `nexora-bind`: BIND primary of the secondary zone `bind-demo.kw.` (ClusterIP 10.43.200.53:5353)                                                                                                                    |
| `bootstrap.sh`                      | API bootstrap over HTTPS: admin, upstreams, block list, resolution, RPZ, demo zones, filter categories, join token, removal of the former engine group `edge-b`; never prunes engines by node name                 |

## Operator e2e (namespace nexora-optest)

`scripts/kw-operator-e2e.sh [--tag TAG] [--skip-build] [--keep]` proves the Kubernetes operator
(`docs/operations.md`, "Install with the Kubernetes operator") on kw without touching production. It
runs from the laptop with kube context `kw` (`NEXORA_KW_CONTEXT`):

1. Builds and pushes `nexora-engine`, `nexora-mgmt` and `nexora-operator` at `sha-<7>` from the
   committed tree (`git archive HEAD`, so uncommitted changes are not in the images); `--skip-build`
   reuses `--tag`.
2. Creates the namespace `nexora-optest` with the label `nexora.io/e2e=operator`, or reuses it only when
   it carries that label.
3. Server-side applies `deploy/operator/crds/` and installs `deploy/helm/nexora-operator` as release
   `nexora-operator` in `nexora-optest` with `rbac.scope=namespace` (it watches only that namespace).
4. Copies the MinIO root credentials into the Secret `optest-s3` (never printed), starts the probe pod
   `probe` (dig, dnsperf, curl, psql) and creates the bucket `nexora-optest` on
   `minio.minio.svc.cluster.local:9000`.
5. Runs `TestKwOperator` (`go test -tags kwe2e ./test/kw` in `operator/`) with the installation and
   engine groups in `operator/test/kw/testdata/`: CNPG with two instances and backups to
   `s3://nexora-optest/<run timestamp>`, two management replicas, the `default` group as instances `a`
   and `b` and an `edge` group, every Service `ClusterIP`. Subtests: `guards`, `install`,
   `engine-groups`, `rolling-update`, `join-token-rotation`, `prune`, `cnpg-failover`,
   `cnpg-backup-restore`, `delete-retains-state`.
6. Unless `--keep`: deletes the installation and waits for the engine pods, deletes the CNPG clusters,
   removes the run's S3 prefix and the bucket, runs a cleanup Job per node that removes
   `/var/lib/nexora-optest`, deletes the engine groups while the operator can still run their
   finalizers, uninstalls the operator and deletes the namespace. A failed cleanup step exits non-zero.
   The two CRDs stay installed (cluster-scoped, unused by production).

Guards: the script refuses the namespace `nexora` and the nodes `master-12` and `master-13`, which carry
the production addresses; the `guards` subtest renders the installation first and fails the run (before
anything is applied) on a namespace other than `nexora-optest`, a context other than `kw`, a node list
without exactly three nodes or with `master-12`/`master-13`, any rendered LoadBalancer or NodePort
Service, any `loadBalancerIP`, or an object outside `nexora-optest`. Engines run only on `worker-21`,
`worker-22` and `worker-23` (`NEXORA_OPTEST_NODES`), with hostPath prefix `/var/lib/nexora-optest`.
Check production before and after a run: `kubectl --context kw -n nexora get nexorainstallations`
prints `No resources found`, and `kubectl --context kw -n nexora get svc nexora-dns nexora-dns-2 -o wide`
still shows `192.168.10.136` and `192.168.10.139`.

`--keep` leaves the namespace, workloads, database, S3 prefix and node directories for debugging
(`kubectl --context kw -n nexora-optest describe nxi nexora-optest`, `get nxeg`, the operator's log);
debug only in `nexora-optest`, never in `nexora`. Clean up afterwards by running the script's cleanup
sequence by hand or a run without `--keep`.

What the run measures:

- `rolling-update` changes `engine.workers` and requires zero lost queries from a fresh-socket probe
  (one `dig` per query, 5 queries/s per instance Service, at least 960 sent, no gap over 1 s, from before
  the change until every pod is ready). `dnsperf` runs too, but kw's Cilium socket load balancer destroys
  its connected UDP socket when the first old pod leaves the Service (`ECONNABORTED`), which is a client
  socket event rather than a lost query; it is asserted only when it completes.
- `cnpg-failover` deletes the primary pod and measures the time to a new primary, a healthy API and a
  group change on every engine.
- `cnpg-backup-restore` takes a `Backup` and restores it into a new one-instance cluster
  `nexora-db-restore`.
- `delete-retains-state` checks that deleting the `NexoraInstallation` removes the workloads and keeps
  the `Cluster` and the Secrets `nexora-optest-ca`, `-kek` and `-operator-token`.

Last recorded result (2026-09-15, images `dev-m9-8483b44`, details in `.procoder/notes/plan-review.md`):
every subtest passed. Ready after 1m54s; the roll replaced every engine pod in 29 s with 0 of 1174 and 0
of 1173 probe queries lost; join token rotation 31 s (missing Secret) and 1m2s (renewal), with at most
one or two active tokens per group; new primary 50 s after the deletion (43 s in the previous run), API
healthy 5 s later, the group change on every engine at 58 s; backup 32 s and restore verified 1m30s
later; workloads gone 18 s after deleting the installation.

## Addresses

- GUI/API: `https://nexora.kw.watteel.lab` only (ingress, certificate from the `cluster-ca` ClusterIssuer;
  plain `http://nexora.kw.watteel.lab` answers 308 to HTTPS). Session cookies are `Secure`. The
  LoadBalancer IP `192.168.10.135` has no HTTP port, so there is no cleartext login path.
- Engine gRPC: `nexora-mgmt-grpc.nexora.svc.cluster.local:9443` in the cluster,
  `192.168.10.135:9443` outside (both in the server certificate).
- DNS target, engine group `default`: a/master-12 and c/master-11 behind `nexora-dns`
  `192.168.10.136` (pair `dns136`); b/master-13 and d/master-11 behind `nexora-dns-2`
  `192.168.10.139` (pair `dns139`). Services select `nexora.io/failover-pair`, not policy groups.
  c/d have separate state directories `/var/lib/nexora/nexora-engine-c` and `nexora-engine-d`
  and node-name prefixes `c-`/`d-`; a/b retain their original identities and paths.
  Both VIPs serve 53 UDP/TCP, DoT 853/TCP, DoQ 853/UDP and DoH
  `https://192.168.10.136/dns-query` (443/TCP; `.139` likewise) — hand out both `192.168.10.136` and
  `192.168.10.139` as DNS servers to LAN clients. All engines share the group's ConfigMap; only a/b
  retain the historical state directory name (`/var/lib/nexora/nexora-engine`) on their distinct nodes. The serving certificate names `dns.nexora.kw.watteel.lab`, `192.168.10.136`
  and `192.168.10.139` (a certificate issued before the removal of `edge-b` also still names
  `192.168.10.137`, which is unused) and is issued by the Nexora CA (`nexora-ca`), e.g.
  `kdig @192.168.10.136 +tls-ca=/work/kw-ca.crt +tls-hostname=dns.nexora.kw.watteel.lab example.com`
  (`+https`, `+quic` likewise).
- The DNS Services use `externalTrafficPolicy: Local`, so engines (per-client policy, query log) see
  the real client address. With `Local`, an address only answers when kube-vip announces it from the
  node of a Ready member (`master-12` or `master-11` for `.136`, `master-13` or `master-11`
  for `.139`); check the leases below after
  kube-vip changes or node maintenance.
- kube-vip was upgraded on 2026-09-14 from v0.8.7 to v1.2.3 (DaemonSet `kube-system/kube-vip-ds`,
  image `ghcr.io/kube-vip/kube-vip:v1.2.3`; env `vip_subnet=32` added because v1 no longer reads
  `vip_cidr`; ClusterRole `system:kube-vip-role` gained `nodes: patch` and `pods: list`), because
  v0.8.7 moved a `Local`-policy VIP whenever its tracked endpoint went away, which broke
  zero-downtime engine updates.
- kube-vip (DaemonSet `kube-system/kube-vip-ds`, applied by hand, not by this repository) runs with
  per-service election (`svc_election=true`) and `vip_nodename` from `spec.nodeName`, so each
  LoadBalancer IP is announced by one control-plane node and `Local` services match the Kubernetes node
  names of their endpoints (without `vip_nodename` kube-vip uses the OS hostname, e.g. `km02`, never
  matches `master-12`, and leaves `Local` services pending). The kube-vip pool (`kube-system/kubevip`,
  `range-global`) is `192.168.10.120-137,139-154` (`.138` is another device; UniFi DHCP excludes
  139–154). Inspect lease holders with
  `kubectl --context kw -n nexora get lease kubevip-nexora-dns kubevip-nexora-dns-2`;
  each must have a Ready endpoint for its VIP. Do not
  repeatedly delete leases to force placement while clients depend on DNS.
- The approved topology uses only `.136` and `.139`; no third client address is planned.
- Moving a home network over: point DHCP clients at `.136` and `.139`, but keep the gateway's own
  upstream DNS and the kw nodes' resolver (`192.168.10.1`) independent of Nexora, or the cluster ends up
  depending on its own DNS. Record any sampled DNS failures and ARP convergence during rollout;
  finite successful samples are not a guarantee against all loss.
- Engine metrics: `nexora-engine-metrics.nexora.svc.cluster.local:9153`; Prometheus (`kps`) scrapes
  mgmt and engines through the ServiceMonitor `monitoring/nexora`, and loads the PrometheusRule
  `monitoring/nexora`.

## Secrets

No key material or password is in git. These secrets were created during initial provisioning.
The guarded upgrade refuses missing persistent secrets; restore them from backup, never generate
replacement CA/KEK material to get past the gate. Certificate rotation is a separate operation:

- `nexora-ca` (`ca.crt`, `ca.key`), originally provisioned with (not a recovery procedure):

  ```sh
  go run ./mgmt/cmd/nexora-mgmt ca init --out "$tmp/ca"
  kubectl --context kw -n nexora create secret generic nexora-ca \
    --from-file=ca.crt="$tmp/ca/ca.crt" --from-file=ca.key="$tmp/ca/ca.key"
  ```

- `nexora-kek` (`kek`: 32 random bytes, base64), originally generated with
  `openssl rand -base64 32`, mounted into nexora-mgmt as `NEXORA_KEK_FILE=/etc/nexora/kek/kek`. It
  seals RPZ TSIG secrets, TSIG keys and KEK-backed DNSSEC private keys; losing it makes them
  unreadable, so back it up outside git.

- `nexora-demo-tsig` (`name` = `nexora-demo-xfr.`, `algorithm` = `hmac-sha256`, `secret`, and
  `named.key` for BIND), originally generated with `openssl rand -base64 32`; `bootstrap.sh`
  registers the same secret in Nexora. Read it with
  `kubectl --context kw -n nexora get secret nexora-demo-tsig -o jsonpath='{.data.secret}' | base64 -d`.

- `nexora-admin` (`username`, `password`), by `bootstrap.sh` with a random password, then used for
  first-run setup. Read it with:

  ```sh
  kubectl --context kw -n nexora get secret nexora-admin -o jsonpath='{.data.password}' | base64 -d
  ```

- `nexora-dns-tls` (type `kubernetes.io/tls`), the DoT/DoH/DoQ serving certificate, by
  the original provisioning workflow using `nexora-mgmt ca issue-dns` from `nexora-ca` (90 days). nexora-mgmt
  reloads it every 30 s and pushes it to the engines; to rotate, replace the Secret.

- `nexora-join-token` (`join-token`), by `bootstrap.sh` from `POST /api/v1/join-tokens`
  (engine group `default`, valid one year, reusable by every engine pod).
- `nexora-db-app` is generated by CNPG.
- `nexora-clickhouse` (`writer-password`, `reader-password`: 32 random bytes each, base64), by
  `scripts/kw-deploy.sh`; the ClickHouse users `nexora_writer` (collector) and `nexora_reader` read
  them from the environment (`from_env` in `users.d/nexora.xml`).

## Key storage and HSMs

kw stores key material under the key-encryption key (`nexora-kek`). The nexora-mgmt image is built
with cgo on `debian:trixie-slim` (glibc), so it can load a PKCS#11 module, but it ships none. To use
an HSM, mount the vendor's module (and whatever configuration or client files it needs) into the
pod, put the user PIN in a Secret, and set all three of `NEXORA_PKCS11_MODULE` (module path),
`NEXORA_PKCS11_TOKEN_LABEL` and `NEXORA_PKCS11_PIN_FILE`; new DNSSEC keys then default to the
`pkcs11` backend; keep `NEXORA_KEK_FILE` set so existing KEK envelopes stay readable. The module must be built for
glibc on the image's architecture. PKCS#11 with SoftHSM2 is exercised by `TestKeyStorageBackends`
in the dev pod, not on kw.

## Authoritative demo zones

`bootstrap.sh` keeps these (idempotent; records it finds are left alone):

- TSIG key `nexora-demo-xfr.` (hmac-sha256, the secret of `nexora-demo-tsig`).
- Primary zone `nexora-demo.kw.`: `ns1` A 192.168.10.136, `www` A/AAAA, `mail` A, apex MX and TXT;
  online DNSSEC signing (ECDSA P-256, NSEC3) with KEK-backed keys; AXFR/IXFR only with the key and
  from pod addresses (`10.42.0.0/16`); RFC 2136 updates only with the key.
- Secondary zone `bind-demo.kw.`, transferred with the key from `nexora-bind` (10.43.200.53:5353),
  served by the engines; transfers out as for `nexora-demo.kw.`.

Manual checks from the dev pod (`kubectl --context kw -n nexora-dev exec -it deploy/toolbox -c toolbox -- bash`,
with the TSIG secret copied to `/work/kw-demo-tsig` like the admin password):

```sh
dig @192.168.10.136 nexora-demo.kw. SOA +dnssec        # flags aa, RRSIG SOA present
# trust anchor from the API: GET /api/v1/zones/{id}/dnssec, the DNSKEY with flags 257, as
#   trust-anchors { nexora-demo.kw. static-key 257 3 13 "<key>"; };
delv @192.168.10.136 -a anchor.conf +root=nexora-demo.kw. nexora-demo.kw. SOA   # ; fully validated
dig @192.168.10.136 nexora-demo.kw. AXFR -y "hmac-sha256:nexora-demo-xfr.:$(cat /work/kw-demo-tsig)"
dig @192.168.10.136 nexora-demo.kw. AXFR                # Transfer failed (REFUSED/NOTAUTH)
printf 'server 192.168.10.136\nzone nexora-demo.kw.\nupdate add test.nexora-demo.kw. 60 A 192.0.2.99\nsend\n' |
  nsupdate -y "hmac-sha256:nexora-demo-xfr.:$(cat /work/kw-demo-tsig)"
dig @192.168.10.136 www.bind-demo.kw. A                 # aa, 192.0.2.53
```

## Filter categories

Categories are off after install. `bootstrap.sh` enables the categories in `NEXORA_KW_CATEGORIES`
(default `malware phishing ads-tracking crypto-mining`; empty for none; an unknown key fails the
bootstrap) with `acknowledge_license: true`, since kw is a non-commercial lab and OISD and URLhaus
are not free for commercial use. It refreshes the enabled sources of a category it newly enabled and
reports a failing source without failing. The engines have an explicit 1 GiB memory limit
(`values-kw.yaml`), so their filter index cap is 512 MiB; with every category (5.1M names, 112 MiB
index) a rebuild peaks at about 830 MiB (see `docs/operations.md`, Filter categories).

`TestKwFilterCategories` enables every catalog category with the real sources (acknowledging the
license notices), refreshes them, waits until all engines applied the version, checks that each
category blocks names taken from one of its sources on `192.168.10.136`, reads `filter_index` from
`GET /engines/{id}/stats` for every engine (at least 1M names, memory, build time and decision time
budgets) and writes that report to `/work/kw-filter-categories.json` in the dev pod. It restores the
previous enabled state of every category afterwards.

The collector (`otelcol.yaml`) renames `nexora.filter` to `nexora.filter.result` and writes
`nexora-querylog-v2-YYYY.MM.DD`; mgmt reads `nexora-querylog-*`, so older `nexora-querylog-YYYY.MM.DD`
indices stay readable (without categories) until they are deleted. `kw-deploy.sh` stamps the
collector config hash into its pod template, so a changed collector config is live before the engines
roll.

Manual checks (laptop):

```sh
dig @192.168.10.136 <name from an enabled source> A    # 0.0.0.0 (e.g. doubleclick.net, ads-tracking)
kdig @192.168.10.139 +https <name> A                   # 0.0.0.0 over DoH (any RFC 8484 client)
kubectl --context kw -n nexora top pod -l app.kubernetes.io/name=nexora-engine
kubectl --context kw -n nexora exec <engine pod> -c engine -- cat /sys/fs/cgroup/memory.peak
```

The GUI query log (Query log, filter `blocked`) shows the category of each blocked name.

## Query-log backends

The collector fans every query-log record out to three destinations: OpenSearch (pipeline `logs`, read
by the console; the kw management plane stays on `opensearch`), ClickHouse (pipeline `logs/clickhouse`
into `nexora.querylog` from `deploy/clickhouse/querylog.sql`, 7-day TTL, written as `nexora_writer`
and read as `nexora_reader`, both passwords in Secret `nexora-clickhouse` keys `writer-password` and
`reader-password`, generated once by `kw-deploy.sh`; the grants live in the users' XML because XML
users cannot receive SQL `GRANT`) and the shared Loki in `monitoring` (pipeline `logs/loki` to
`http://loki.monitoring.svc:3100/otlp`, 168 h retention; nothing in `monitoring` is changed).
The ClickHouse and Loki exporters each queue up to 5,000 batches and retry for up to 5 minutes.
`TestKwQueryLogBackends` sends 20 fresh queries over `192.168.10.136` and `192.168.10.139` and checks
that all three backends return the same records, and the same top names and clients over a settled
ten-minute window. Read the reader password with:

```sh
kubectl --context kw -n nexora get secret nexora-clickhouse -o jsonpath='{.data.reader-password}' | base64 -d
```

## Resolution settings

`bootstrap.sh` keeps kw in recursive mode (iterative resolution from the root servers) with DNSSEC
validation and `validate_forwarded` on (upstreams 1.1.1.1 and 9.9.9.9 stay configured for forward
mode, which `TestKwSmoke/dnssec-forwarded` switches to temporarily), and uploads the RPZ file zone
`rpz.kw.nexora.` (`example.net CNAME .`) once.

Recursion needs direct outbound UDP/TCP 53 to the internet. The UniFi gateway (192.168.10.1) had a
DNS content filter that redirected all outbound port-53 traffic to its own resolver; it is disabled
(issue #1). `TestKwSmoke/recursion` fails with a clear message if that redirect comes back.

Node resolvers: the kw nodes' netplan (`/etc/netplan/netcfg.yaml`, backup `netcfg.yaml.bak-nexora`)
uses `192.168.10.1` as nameserver; they previously listed 8.8.8.8/1.1.1.1, which only worked while
the gateway intercepted DNS. The `watteel.lab.` primary zone (with `kw` a subdomain inside
it, `*.kw.watteel.lab` -> 192.168.10.120) is served by Nexora itself on 192.168.10.136 and .139,
and the UniFi gateway forwards `watteel.lab` back to those two addresses. CoreDNS forwards `.` to
the node resolver, so the chain pod -> CoreDNS -> 192.168.10.1 -> Nexora resolves every
`watteel.lab` name from inside the cluster; no CoreDNS conditional forward is needed. Note the
circularity this creates: Nexora serves the hostname of its own management GUI, so while both
engines are down, reach it by address (the ingress is 192.168.10.120).

## Known limits

- Four-engine migration and strict product acceptance passed on `sha-809cf3a`; controlled forced
  member-failure testing remains outstanding. Successful samples do not prove zero-loss failover.
- Engine state is node-local hostPath. a/b preserve `/var/lib/nexora/nexora-engine`; c/d use separate
  paths. Removing state and a pod re-enrols it under a new identity and fails the rollout binding gate.
- kube-vip (ARP) holds `192.168.10.136` and `192.168.10.139` each on one control-plane node; with
  `externalTrafficPolicy: Local` external queries to a VIP are dropped when it is announced from a
  node without a Ready member of that VIP's pair.
- The engine group `edge-b` (`192.168.10.137`, nodes `worker-24` and `worker-25`) was removed on
  2026-09-14 at the user's request, and the default group went from one engine per node to two
  pinned engines; kw no longer runs engine-group scoping or canary rollouts live.

## Split DNS (views) on kw

- Split-horizon DNS (zone views) is code in this release. This change does not create, activate or change any zone on kw.
- Activation is gated. A named view can be activated only when both kw engines and every live management instance advertise `split_dns.v1`. Check the capability before planning a view.
- The operational steps are in `docs/operations.md` ("Split DNS (views)"). Upgrade management and both engines first, confirm the capability check, then activate.
- ClickHouse query-log tables created before this change need `deploy/clickhouse/querylog.sql` applied. It adds the view columns with `ADD COLUMN IF NOT EXISTS`.
- The kw proof of two observed source networks, signed and unsigned views, and signed secondaries uses temporary zones and is cleaned up by revision. It is a separate unit (U18) and is not part of this change.
