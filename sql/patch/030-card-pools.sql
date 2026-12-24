BEGIN;

SELECT _v.assert_user_is_superuser();

SELECT _v.register_patch('030-card-pools', ARRAY['028-pro-cards']);

-- Card pools (CARDS.md, gift campaign of 2026-12-24). The PRO hand-out
-- (protrial on a VIP upgrade, the ckpro sweep, proctl card -give) takes links
-- from pool 'pro' only. A file imported with proctl card -import -pool <name>
-- is a separate pool for hand campaigns (proctl card -gift to a list of
-- Telegram ids): a gift batch is never eaten by the sweep, and the PRO stock
-- is never spent on a campaign. Rows imported before this patch are the PRO
-- pool.
ALTER TABLE :"schema_name".pro_cards ADD COLUMN IF NOT EXISTS pool text NOT NULL DEFAULT 'pro';

DROP INDEX IF EXISTS :"schema_name".pro_cards_free_idx;
CREATE INDEX IF NOT EXISTS pro_cards_free_idx ON :"schema_name".pro_cards (pool, card_id) WHERE active AND brigade_id IS NULL;

COMMIT;
