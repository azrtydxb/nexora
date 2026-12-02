-- +goose Up
-- Split-horizon DNS: per-view bindings (spec S-8, S-13; review designs (b), (c), (d)).
--
--  * zone_view_transfer_bindings: an authenticated transfer key selects one concrete view of a
--    family (AXFR/IXFR and apex SOA only). A key binds to at most one view per family.
--  * zone_view_notify_bindings / zone_view_upstream_bindings: relational mirrors of the
--    notify_targets and primaries JSON of each zone, maintained by a trigger so every writer is
--    covered. They exist so the database rejects ambiguous tuples inside one family:
--    two views notifying the same ip:port with the same (or no) key, and two views pulling
--    from the same (upstream, key, local source address).
--  * zones.binding_revision: bumped whenever one of a view's bindings or its kind changes, so
--    in-flight refresh, NOTIFY and transfer work pinned to an older revision is rejected.
--
-- A binding row names the concrete view (view_id) and its family (family_id, the default zone);
-- for the default view both are the same id.
ALTER TABLE zones ADD COLUMN binding_revision bigint NOT NULL DEFAULT 1;

CREATE TABLE zone_view_transfer_bindings (
    family_id  uuid NOT NULL REFERENCES zones (id) ON DELETE CASCADE,
    view_id    uuid NOT NULL REFERENCES zones (id) ON DELETE CASCADE,
    tsig_key_id uuid NOT NULL REFERENCES tsig_keys (id) ON DELETE RESTRICT,
    created_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT zone_view_transfer_key_unique UNIQUE (family_id, tsig_key_id)
);
CREATE INDEX zone_view_transfer_bindings_view ON zone_view_transfer_bindings (view_id);

CREATE TABLE zone_view_notify_bindings (
    family_id   uuid NOT NULL REFERENCES zones (id) ON DELETE CASCADE,
    view_id     uuid NOT NULL REFERENCES zones (id) ON DELETE CASCADE,
    address     text NOT NULL,
    tsig_key_id uuid
);
CREATE UNIQUE INDEX zone_view_notify_unique ON zone_view_notify_bindings
    (family_id, address, (COALESCE(tsig_key_id, '00000000-0000-0000-0000-000000000000'::uuid)));
CREATE INDEX zone_view_notify_bindings_view ON zone_view_notify_bindings (view_id);

CREATE TABLE zone_view_upstream_bindings (
    family_id     uuid NOT NULL REFERENCES zones (id) ON DELETE CASCADE,
    view_id       uuid NOT NULL REFERENCES zones (id) ON DELETE CASCADE,
    address       text NOT NULL,
    tsig_key_id   uuid,
    local_address text NOT NULL DEFAULT '',
    nat_ack       boolean NOT NULL DEFAULT false
);
CREATE UNIQUE INDEX zone_view_upstream_unique ON zone_view_upstream_bindings
    (family_id, address, (COALESCE(tsig_key_id, '00000000-0000-0000-0000-000000000000'::uuid)), local_address);
CREATE INDEX zone_view_upstream_bindings_view ON zone_view_upstream_bindings (view_id);

-- A transfer binding must name a view of its own family (the default or one of its views).
-- +goose StatementBegin
CREATE FUNCTION zone_view_binding_family_check() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM zones z WHERE z.id = NEW.view_id
                   AND ((z.id = NEW.family_id AND z.view_of IS NULL) OR z.view_of = NEW.family_id)) THEN
        RAISE EXCEPTION 'transfer binding view % does not belong to family %', NEW.view_id, NEW.family_id
            USING ERRCODE = '23514', CONSTRAINT = 'zone_view_binding_family';
    END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER zone_view_transfer_bindings_family BEFORE INSERT OR UPDATE ON zone_view_transfer_bindings
    FOR EACH ROW EXECUTE FUNCTION zone_view_binding_family_check();

-- Mirror the endpoint JSON of a zone into the binding tables.
-- +goose StatementBegin
CREATE FUNCTION zone_view_sync_endpoints() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
DECLARE
    fam uuid := COALESCE(NEW.view_of, NEW.id);
BEGIN
    IF TG_OP = 'UPDATE' AND NEW.notify_targets IS NOT DISTINCT FROM OLD.notify_targets
       AND NEW.primaries IS NOT DISTINCT FROM OLD.primaries AND NEW.view_of IS NOT DISTINCT FROM OLD.view_of THEN
        RETURN NULL;
    END IF;
    DELETE FROM zone_view_notify_bindings WHERE view_id = NEW.id;
    INSERT INTO zone_view_notify_bindings (family_id, view_id, address, tsig_key_id)
        SELECT DISTINCT fam, NEW.id, e ->> 'address', NULLIF(e ->> 'tsig_key_id', '')::uuid
        FROM jsonb_array_elements(CASE WHEN jsonb_typeof(NEW.notify_targets) = 'array' THEN NEW.notify_targets ELSE '[]'::jsonb END) e;
    DELETE FROM zone_view_upstream_bindings WHERE view_id = NEW.id;
    INSERT INTO zone_view_upstream_bindings (family_id, view_id, address, tsig_key_id, local_address, nat_ack)
        SELECT DISTINCT fam, NEW.id, e ->> 'address', NULLIF(e ->> 'tsig_key_id', '')::uuid,
               COALESCE(e ->> 'local_address', ''), COALESCE((e ->> 'local_address_nat_ack')::boolean, false)
        FROM jsonb_array_elements(CASE WHEN jsonb_typeof(NEW.primaries) = 'array' THEN NEW.primaries ELSE '[]'::jsonb END) e;
    RETURN NULL;
END $$;
-- +goose StatementEnd
CREATE TRIGGER zones_view_sync_endpoints AFTER INSERT OR UPDATE OF notify_targets, primaries, view_of ON zones
    FOR EACH ROW EXECUTE FUNCTION zone_view_sync_endpoints();

-- Existing zones: mirror what they already hold. Each is its own family, so nothing can conflict.
INSERT INTO zone_view_notify_bindings (family_id, view_id, address, tsig_key_id)
    SELECT DISTINCT z.id, z.id, e ->> 'address', NULLIF(e ->> 'tsig_key_id', '')::uuid
    FROM zones z, jsonb_array_elements(CASE WHEN jsonb_typeof(z.notify_targets) = 'array' THEN z.notify_targets ELSE '[]'::jsonb END) e;
INSERT INTO zone_view_upstream_bindings (family_id, view_id, address, tsig_key_id, local_address, nat_ack)
    SELECT DISTINCT z.id, z.id, e ->> 'address', NULLIF(e ->> 'tsig_key_id', '')::uuid,
           COALESCE(e ->> 'local_address', ''), COALESCE((e ->> 'local_address_nat_ack')::boolean, false)
    FROM zones z, jsonb_array_elements(CASE WHEN jsonb_typeof(z.primaries) = 'array' THEN z.primaries ELSE '[]'::jsonb END) e;

-- binding_revision moves with anything a pinned refresh, NOTIFY or transfer decision depends on.
-- +goose StatementBegin
CREATE FUNCTION zone_view_bump_binding_revision() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
BEGIN
    IF NEW.notify_targets IS DISTINCT FROM OLD.notify_targets OR NEW.primaries IS DISTINCT FROM OLD.primaries
       OR NEW.kind IS DISTINCT FROM OLD.kind OR NEW.transfer_tsig_key_id IS DISTINCT FROM OLD.transfer_tsig_key_id
       OR NEW.view_of IS DISTINCT FROM OLD.view_of THEN
        NEW.binding_revision := OLD.binding_revision + 1;
    END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER zones_bump_binding_revision BEFORE UPDATE ON zones
    FOR EACH ROW EXECUTE FUNCTION zone_view_bump_binding_revision();

-- +goose StatementBegin
CREATE FUNCTION zone_view_transfer_binding_changed() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
BEGIN
    IF TG_OP <> 'DELETE' THEN
        UPDATE zones SET binding_revision = binding_revision + 1 WHERE id = NEW.view_id;
    END IF;
    IF TG_OP <> 'INSERT' AND (TG_OP = 'DELETE' OR OLD.view_id IS DISTINCT FROM NEW.view_id) THEN
        UPDATE zones SET binding_revision = binding_revision + 1 WHERE id = OLD.view_id;
    END IF;
    RETURN NULL;
END $$;
-- +goose StatementEnd
CREATE TRIGGER zone_view_transfer_bindings_changed AFTER INSERT OR UPDATE OR DELETE ON zone_view_transfer_bindings
    FOR EACH ROW EXECUTE FUNCTION zone_view_transfer_binding_changed();

-- +goose Down
DROP TRIGGER zone_view_transfer_bindings_changed ON zone_view_transfer_bindings;
DROP FUNCTION zone_view_transfer_binding_changed();
DROP TRIGGER zones_bump_binding_revision ON zones;
DROP FUNCTION zone_view_bump_binding_revision();
DROP TRIGGER zones_view_sync_endpoints ON zones;
DROP FUNCTION zone_view_sync_endpoints();
DROP TRIGGER zone_view_transfer_bindings_family ON zone_view_transfer_bindings;
DROP FUNCTION zone_view_binding_family_check();
DROP TABLE zone_view_upstream_bindings;
DROP TABLE zone_view_notify_bindings;
DROP TABLE zone_view_transfer_bindings;
ALTER TABLE zones DROP COLUMN binding_revision;
