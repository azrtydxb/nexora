-- +goose Up
-- A filter category has three states instead of an on/off flag: off (in effect for nobody, groups
-- that select it keep the selection), groups (in effect only for policy groups that select it) and
-- everyone (ungrouped clients get it, and so do groups that select it). Existing installs keep their
-- behaviour: enabled becomes everyone; a disabled category that a policy group selects was already
-- in effect for that group, so it becomes groups; any other disabled category is off.
ALTER TABLE filter_categories
    ADD COLUMN mode text NOT NULL DEFAULT 'off' CHECK (mode IN ('off', 'groups', 'everyone'));
UPDATE filter_categories c SET mode = CASE
    WHEN c.enabled THEN 'everyone'
    WHEN EXISTS (SELECT 1 FROM policy_groups g WHERE c.key = ANY (g.category_keys)) THEN 'groups'
    ELSE 'off' END;
-- enabled stays for one release so management pods still on the old version keep working during a
-- rolling upgrade; the new code neither reads nor writes it.
-- debt: drop filter_categories.enabled in the next release's migration, once no deployment can run an
-- older management plane against this schema.

-- +goose Down
UPDATE filter_categories SET enabled = (mode = 'everyone');
ALTER TABLE filter_categories DROP COLUMN mode;
