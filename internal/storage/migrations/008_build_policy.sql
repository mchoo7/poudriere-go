-- Earlier builds have a plan and environment hash but no separate record
-- of the package selection, QA and builder policies.
ALTER TABLE builds ADD COLUMN policy_hash TEXT NOT NULL DEFAULT '';
