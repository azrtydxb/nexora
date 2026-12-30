# Nexora

A fast DNS server: a Rust engine (forwarding, recursion, DNSSEC validation and
signing, authoritative zones with transfers and dynamic updates, blocklists,
per-client policy, RPZ, DoT/DoH/DoQ) managed by a stateless Go management plane
with a React GUI, from one host to a fleet of engines in engine groups with
staged, health-gated configuration rollouts.

- `nexora-engine` answers DNS, dials out to the management plane over mTLS and
  keeps serving its last configuration when the management plane is away.
- `nexora-mgmt` serves the GUI, the HTTP API (`/api/v1`, described by
  `mgmt/api/openapi.yaml`) and the engine control service. Run as many replicas
  as you like; all state is in PostgreSQL.

## Quick start

Nexora runs on Kubernetes. Install it with the Helm chart in
`deploy/helm/nexora` ("Install with Helm" in `docs/operations.md`) or with the
operator (`operator/`, `deploy/helm/nexora-operator`; "Install with the
Kubernetes operator" in `docs/operations.md`).

## Documentation

- `docs/operations.md`: install, first-run setup, enrolling engines, TLS, key
  storage, upgrade, backup and restore, rollouts, engine lifecycle, monitoring,
  performance, known limitations, troubleshooting
- `docs/architecture.md`: how Nexora is built
- `deploy/kw/README.md`: the lab deployment on the kw cluster

## Development

The engine is Linux-only; builds and tests run in the kw dev pod:
`scripts/dev-exec.sh make build`, `scripts/dev-exec.sh make e2e`. Other
targets: `make lint`, `make engine-test`, `make mgmt-test`, `make web-test`,
`make bench`. Generated sources (`gen/go/`, `mgmt/internal/api/gen.go`,
`web/src/api/schema.d.ts`) are regenerated on a workstation with `make proto`.
Release images are built by `.github/workflows/images.yml`.

## License

Nexora is licensed under the [Apache License 2.0](LICENSE).
