#!/usr/bin/env bash
# Run the kw acceptance tests (TestKwSmoke, TestKwSmokeM4, TestKwSmokeM8, TestKwFullProduct, TestKwFilterCategories, TestKwSmokeAI, TestKwQueryLogBackends, TestKwSplitDNS)
# in the dev pod against the live deployment. By default the deployment is the four-engine paired
# topology. --two-engine checks the two-engine topology (two scheduled engines, one per DNS VIP) instead.
# TestKwSplitDNS creates and cascade-deletes split-dns-acceptance.nexora-smoke.test only; set
# NEXORA_KW_SKIP_SPLIT_DNS=1 to skip it (optional: NEXORA_KW_SPLIT_RUNNER_CIDR, NEXORA_KW_SPLIT_OUTSIDE_SOURCE).
# TestKwFilterCategories writes per-engine filter index memory and decision time to
# /work/kw-filter-categories.json in the toolbox pod.
#   scripts/kw-acceptance.sh [--two-engine] [go test -run pattern]   # default 'TestKwSmoke|TestKwSmokeM8|TestKwFullProduct|TestKwFilterCategories|TestKwSmokeAI|TestKwQueryLogBackends|TestKwSplitDNS'
set -euo pipefail
topology=paired
engines=4
if [ "${1:-}" = --two-engine ]; then
	topology=two-engine
	engines=2
	shift
elif [ "${1:-}" = --paired ]; then
	shift
fi
# Independently pinned inventory: JSON array of {id,node_name,engine_group_id}.
# Supply persistent UUID bindings; never derive this from the API under test.
: "${NEXORA_KW_EXPECTED_ENGINES:?set independently verified expected engine UUID/name/group bindings}"
ctx="${NEXORA_KW_CONTEXT:-kw}"
run="${1:-TestKwSmoke|TestKwSmokeM8|TestKwFullProduct|TestKwFilterCategories|TestKwSmokeAI|TestKwQueryLogBackends|TestKwSplitDNS}"
# Kubernetes endpoint membership and independent persisted UUID bindings must
# pass before API/query-log acceptance; observing only one VIP backend is not HA.
"$(dirname "$0")/kw-preflight.sh" --topology "$topology"
k() { kubectl --context "$ctx" -n nexora "$@"; }
pod() { kubectl --context "$ctx" -n nexora-dev exec -i deploy/toolbox -c toolbox -- sh -c "$1"; }
k get secret nexora-ca -o jsonpath='{.data.ca\.crt}' | base64 -d | pod 'cat > /work/kw-ca.crt'
k get secret nexora-ingress-tls -o jsonpath='{.data.ca\.crt}' | base64 -d | pod 'cat > /work/kw-cluster-ca.crt'
k get secret nexora-admin -o jsonpath='{.data.password}' | base64 -d | pod 'umask 077; cat > /work/kw-admin-password'
k get secret nexora-clickhouse -o jsonpath='{.data.reader-password}' | base64 -d | pod 'umask 077; cat > /work/kw-clickhouse-password'

engines_scheduled=$(k get daemonsets -l app.kubernetes.io/name=nexora-engine -o jsonpath='{range .items[*]}{.status.desiredNumberScheduled}{"\n"}{end}' |
	awk '{n += $1} END {print n + 0}')
[ "$engines_scheduled" = "$engines" ] || {
	echo "$topology acceptance requires $engines scheduled engines, found $engines_scheduled" >&2
	exit 1
}
engine_ip=$(k get pods -l app.kubernetes.io/name=nexora-engine,nexora.io/engine-instance=a --field-selector=status.phase=Running \
	-o jsonpath='{.items[0].status.podIP}')

split_dns=1
[ "${NEXORA_KW_SKIP_SPLIT_DNS:-}" = 1 ] && split_dns=0

exec "$(dirname "$0")/dev-exec.sh" env \
	NEXORA_KW_M8=1 NEXORA_KW_SPLIT_DNS="$split_dns" \
	NEXORA_KW_SPLIT_RUNNER_CIDR="${NEXORA_KW_SPLIT_RUNNER_CIDR:-}" NEXORA_KW_SPLIT_OUTSIDE_SOURCE="${NEXORA_KW_SPLIT_OUTSIDE_SOURCE:-}" \
	NEXORA_KW_EXPECTED_ENGINES="$NEXORA_KW_EXPECTED_ENGINES" \
	NEXORA_KW_DNS_ADDR=192.168.10.136:53 NEXORA_KW_DNS_ADDR_2=192.168.10.139:53 NEXORA_KW_ENGINE_ADDR="${engine_ip}:53" \
	NEXORA_KW_API_URL=https://nexora.kw.watteel.lab \
	NEXORA_KW_API_CA_FILE=/work/kw-cluster-ca.crt NEXORA_KW_ENCRYPTED_ADDR=192.168.10.136 \
	NEXORA_KW_CA_FILE=/work/kw-ca.crt NEXORA_KW_DNS_TLS_NAME=dns.nexora.kw.watteel.lab NEXORA_KW_ENGINES="$engines_scheduled" \
	NEXORA_KW_MGMT_LB_IP=192.168.10.135 NEXORA_KW_ADMIN_PASSWORD_FILE=/work/kw-admin-password \
	NEXORA_KW_PROMETHEUS_URL=http://kps-prometheus.monitoring.svc:9090 NEXORA_KW_FILTER_REPORT=/work/kw-filter-categories.json \
	NEXORA_KW_OPENSEARCH_URL=http://opensearch.nexora.svc.cluster.local:9200 \
	NEXORA_KW_CLICKHOUSE_URL=http://clickhouse.nexora.svc.cluster.local:8123 \
	NEXORA_KW_CLICKHOUSE_PASSWORD_FILE=/work/kw-clickhouse-password NEXORA_KW_LOKI_URL=http://loki.monitoring.svc:3100 \
	go test -count=1 -v -p 1 -timeout 75m -run "$run" ./e2e/ ./mgmt/internal/querylog/e2e/
