BEGIN;

SELECT _v.assert_user_is_superuser();

SELECT _v.register_patch('031-billing-users', ARRAY['027-pro']);

-- The brigade's billing user at the partner when it is NOT the brigade's own
-- (obfuscated) id. The partner keeps one billing user per Telegram id for
-- life, bound by the first /reserve ever made for that person; a later brigade
-- of the same person (a VIP reservation that was never paid, a deleted brigade
-- re-created, a free brigade taking PRO) cannot get a user of its own, so its
-- payments land on that first user and its keys must be issued there. This
-- table records which user a brigade lives on (PRO_STATE_TRIAL.md row 45):
-- no row = the brigade's own id (partner.Config.UserID), as before.
--   source: who learned it - reserve (the bot's reservebrigade before the
--           pay pushes), prokey (a key issue by Telegram id), proctl (by hand)
CREATE TABLE IF NOT EXISTS :"schema_name".brigadier_billing_users (
        brigade_id                      uuid NOT NULL,
        user_id                         uuid NOT NULL,
        source                          text NOT NULL DEFAULT '',
        bound_at                        timestamp without time zone NOT NULL DEFAULT (NOW() AT TIME ZONE 'UTC'),
        update_time                     timestamp without time zone NOT NULL DEFAULT (NOW() AT TIME ZONE 'UTC'),
        FOREIGN KEY (brigade_id)        REFERENCES :"schema_name".brigadiers_ids (brigade_id),
        PRIMARY KEY (brigade_id)
);

CREATE INDEX IF NOT EXISTS brigadier_billing_users_user_idx ON :"schema_name".brigadier_billing_users (user_id);

DO $$
BEGIN
    CREATE TRIGGER brigadier_billing_users_update_time_trigger BEFORE INSERT OR UPDATE ON "head".brigadier_billing_users FOR EACH ROW EXECUTE PROCEDURE update_timestamp();
EXCEPTION
    WHEN duplicate_object THEN
        RAISE NOTICE 'Trigger brigadier_billing_users_update_time_trigger already exists. Ignoring...';
END$$;

GRANT
        SELECT,UPDATE,INSERT,DELETE
ON
        :"schema_name".brigadier_billing_users
TO
        :"head_vpnapi_dbuser";

COMMIT;
