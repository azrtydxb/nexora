-- +goose Up
-- Split-horizon DNS: a zone family is one default zone row (view_of IS NULL) plus named views
-- (view_of = default id). Every row keeps its own records, SOA, serial, image and journal.
-- Existing zones become defaults unchanged.
ALTER TABLE zones
    ADD COLUMN view_of         uuid REFERENCES zones (id) ON DELETE RESTRICT,
    ADD COLUMN view_name       text,
    ADD COLUMN state           text NOT NULL DEFAULT 'active',
    ADD COLUMN config_revision bigint NOT NULL DEFAULT 1;
ALTER TABLE zones
    ADD CONSTRAINT zones_view_pair CHECK ((view_of IS NULL) = (view_name IS NULL)),
    ADD CONSTRAINT zones_view_state CHECK (state IN ('staged', 'active')),
    ADD CONSTRAINT zones_default_active CHECK (view_of IS NOT NULL OR state = 'active'),
    ADD CONSTRAINT zones_view_label CHECK (view_name IS NULL OR (view_name ~ '^[a-z0-9-]{1,63}$' AND view_name <> 'default')),
    ADD CONSTRAINT zones_view_unique UNIQUE (view_of, view_name),
    -- Target of the composite FK that ties a CIDR row to its view and family.
    ADD CONSTRAINT zones_id_view_of UNIQUE (id, view_of);
ALTER TABLE zones DROP CONSTRAINT zones_name_key;
CREATE UNIQUE INDEX zones_default_name ON zones (name) WHERE view_of IS NULL;

-- Client prefixes of a named view. family_id is the default zone of the view's family, so
-- equal canonical prefixes are rejected within a family, also under concurrency (the primary
-- key serialises them). The same prefix in two different families is fine.
CREATE TABLE zone_view_cidrs (
    family_id uuid NOT NULL,
    cidr      cidr NOT NULL CHECK (NOT (cidr <<= '::ffff:0:0/96'::cidr)),
    view_id   uuid NOT NULL,
    PRIMARY KEY (family_id, cidr),
    FOREIGN KEY (view_id, family_id) REFERENCES zones (id, view_of) ON DELETE CASCADE
);
CREATE INDEX zone_view_cidrs_view ON zone_view_cidrs (view_id);

-- Family invariants that span rows. Constraint triggers are deferred so a view and its CIDRs can
-- be written in one transaction. The default row is locked first (FOR NO KEY UPDATE does not
-- conflict with the FK key-share locks) so concurrent writers to one family are serialised and
-- the counts below see each other's committed work.
-- +goose StatementBegin
CREATE FUNCTION zone_views_check_family(root uuid) RETURNS void LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
DECLARE
    d  zones;
    v  zones;
    n  integer := 0;
    c  integer;
BEGIN
    PERFORM 1 FROM zones WHERE id = root FOR NO KEY UPDATE;
    SELECT * INTO d FROM zones WHERE id = root;
    IF NOT FOUND THEN
        RETURN;
    END IF;
    FOR v IN SELECT * FROM zones WHERE view_of = root ORDER BY id LOOP
        n := n + 1;
        IF d.view_of IS NOT NULL THEN
            RAISE EXCEPTION 'zone view % of % is nested under another view', v.view_name, d.name
                USING ERRCODE = '23514', CONSTRAINT = 'zone_views_no_nesting';
        END IF;
        IF v.name <> d.name THEN
            RAISE EXCEPTION 'zone view % must have the name of its default zone %', v.view_name, d.name
                USING ERRCODE = '23514', CONSTRAINT = 'zone_views_same_name';
        END IF;
        IF v.engine_group_id IS DISTINCT FROM d.engine_group_id THEN
            RAISE EXCEPTION 'zone view % must have the engine group of its default zone %', v.view_name, d.name
                USING ERRCODE = '23514', CONSTRAINT = 'zone_views_same_engine_group';
        END IF;
        IF v.catalog_zone_id IS NOT NULL THEN
            RAISE EXCEPTION 'zone view % of % cannot belong to a catalog', v.view_name, d.name
                USING ERRCODE = '23514', CONSTRAINT = 'zone_views_no_catalog';
        END IF;
        SELECT count(*) INTO c FROM zone_view_cidrs WHERE view_id = v.id;
        IF c = 0 THEN
            RAISE EXCEPTION 'zone view % of % needs at least one client CIDR', v.view_name, d.name
                USING ERRCODE = '23514', CONSTRAINT = 'zone_views_need_cidr';
        END IF;
        IF c > 128 THEN
            RAISE EXCEPTION 'zone view % of % has % client CIDRs, at most 128 are allowed', v.view_name, d.name, c
                USING ERRCODE = '23514', CONSTRAINT = 'zone_views_max_cidrs';
        END IF;
    END LOOP;
    IF n > 31 THEN
        RAISE EXCEPTION 'zone % has % named views, at most 31 are allowed', d.name, n
            USING ERRCODE = '23514', CONSTRAINT = 'zone_views_max_views';
    END IF;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION zone_views_zone_trigger() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
BEGIN
    IF NEW.view_of IS NULL THEN
        IF TG_OP = 'INSERT' THEN
            RETURN NULL;
        END IF;
        PERFORM zone_views_check_family(NEW.id);
        RETURN NULL;
    END IF;
    -- A row with views of its own cannot itself be a view.
    IF EXISTS (SELECT 1 FROM zones WHERE view_of = NEW.id) THEN
        RAISE EXCEPTION 'zone % has views and cannot be a view itself', NEW.name
            USING ERRCODE = '23514', CONSTRAINT = 'zone_views_no_nesting';
    END IF;
    PERFORM zone_views_check_family(NEW.view_of);
    RETURN NULL;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION zone_views_cidr_trigger() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
BEGIN
    IF TG_OP <> 'INSERT' THEN
        PERFORM zone_views_check_family(OLD.family_id);
    END IF;
    IF TG_OP <> 'DELETE' THEN
        PERFORM zone_views_check_family(NEW.family_id);
    END IF;
    RETURN NULL;
END $$;
-- +goose StatementEnd

CREATE CONSTRAINT TRIGGER zones_view_family
    AFTER INSERT OR UPDATE OF view_of, view_name, name, engine_group_id, catalog_zone_id ON zones
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION zone_views_zone_trigger();
CREATE CONSTRAINT TRIGGER zone_view_cidrs_family
    AFTER INSERT OR UPDATE OR DELETE ON zone_view_cidrs
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION zone_views_cidr_trigger();

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM zones WHERE view_of IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot downgrade: named zone views exist; delete them first';
    END IF;
END $$;
-- +goose StatementEnd
DROP TRIGGER zone_view_cidrs_family ON zone_view_cidrs;
DROP TRIGGER zones_view_family ON zones;
DROP FUNCTION zone_views_cidr_trigger();
DROP FUNCTION zone_views_zone_trigger();
DROP FUNCTION zone_views_check_family(uuid);
DROP TABLE zone_view_cidrs;
DROP INDEX zones_default_name;
ALTER TABLE zones
    DROP CONSTRAINT zones_view_pair,
    DROP CONSTRAINT zones_view_state,
    DROP CONSTRAINT zones_default_active,
    DROP CONSTRAINT zones_view_label,
    DROP CONSTRAINT zones_view_unique,
    DROP CONSTRAINT zones_id_view_of;
ALTER TABLE zones
    DROP COLUMN view_of,
    DROP COLUMN view_name,
    DROP COLUMN state,
    DROP COLUMN config_revision;
ALTER TABLE zones ADD CONSTRAINT zones_name_key UNIQUE (name);
