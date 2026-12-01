-- +goose Up
-- Split-horizon DNS (spec S-10, owner decision Q3): an operator acknowledgement per zone family
-- that its parent delegation is consistent for every resolver context when the family mixes
-- signed and unsigned views below a parent Nexora does not host. Without a row such a mixed
-- family is refused (dnssec.ErrMixedUnacknowledged); the DS union, CDS union and trust cells need
-- no storage (they derive from zone_dnssec, dnssec_keys and the parent's records).
CREATE TABLE zone_family_parent_acks (
    family_id       uuid PRIMARY KEY REFERENCES zones (id) ON DELETE CASCADE,
    acknowledged_by text NOT NULL,
    acknowledged_at timestamptz NOT NULL DEFAULT now(),
    -- revision of the default zone the operator saw when acknowledging
    revision        bigint NOT NULL
);

-- +goose Down
DROP TABLE zone_family_parent_acks;
