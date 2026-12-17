BEGIN;

SELECT _v.assert_user_is_superuser();

SELECT _v.register_patch('028-pro-cards', ARRAY['022-push-messages', '027-pro']);

-- Pool of Generator Card gift links (RuDo Pay, CARDS.md): imported from the
-- provider's CSV (proctl card -import), handed out once per brigade when a
-- brigade becomes paid PRO (protrial on a VIP upgrade, ckpro for every other
-- way into state paid), sent to the brigadier's chat as the push pro.card.
--   active: the link may still be handed out; false once it is given away or
--           disabled by hand (proctl card -disable), never set back by code
--   brigade_id / telegram_id / given_at: who got it, which (covered) chat, when
CREATE TABLE IF NOT EXISTS :"schema_name".pro_cards (
        card_id                         bigserial PRIMARY KEY,
        gift_id                         text NOT NULL DEFAULT '',
        link                            text NOT NULL,
        batch                           text NOT NULL DEFAULT '',
        note                            text NOT NULL DEFAULT '',
        active                          boolean NOT NULL DEFAULT true,
        imported_at                     timestamp without time zone NOT NULL DEFAULT (NOW() AT TIME ZONE 'UTC'),
        brigade_id                      uuid DEFAULT NULL,
        telegram_id                     bigint DEFAULT NULL,
        given_at                        timestamp without time zone DEFAULT NULL,
        update_time                     timestamp without time zone NOT NULL DEFAULT (NOW() AT TIME ZONE 'UTC'),
        FOREIGN KEY (brigade_id)        REFERENCES :"schema_name".brigadiers_ids (brigade_id)
);

CREATE UNIQUE INDEX IF NOT EXISTS pro_cards_link_idx ON :"schema_name".pro_cards (link);
CREATE UNIQUE INDEX IF NOT EXISTS pro_cards_brigade_idx ON :"schema_name".pro_cards (brigade_id) WHERE brigade_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS pro_cards_telegram_idx ON :"schema_name".pro_cards (telegram_id) WHERE telegram_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS pro_cards_free_idx ON :"schema_name".pro_cards (card_id) WHERE active AND brigade_id IS NULL;

DO $$
BEGIN
    CREATE TRIGGER pro_cards_update_time_trigger BEFORE INSERT OR UPDATE ON "head".pro_cards FOR EACH ROW EXECUTE PROCEDURE update_timestamp();
EXCEPTION
    WHEN duplicate_object THEN
        RAISE NOTICE 'Trigger pro_cards_update_time_trigger already exists. Ignoring...';
END$$;

-- Per-push variables for the bot ({"card_url": "..."}): readpush returns them,
-- the bot expands {{name}} in the stage text and button targets. NULL for the
-- pushes that need none.
ALTER TABLE :"schema_name".push_messages ADD COLUMN IF NOT EXISTS vars jsonb DEFAULT NULL;

GRANT
        SELECT,UPDATE,INSERT,DELETE
ON
        :"schema_name".pro_cards
TO
        :"head_vpnapi_dbuser";

GRANT
        USAGE, SELECT
ON SEQUENCE
        :"schema_name".pro_cards_card_id_seq
TO
        :"head_vpnapi_dbuser";

COMMIT;
