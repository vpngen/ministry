BEGIN;

SELECT _v.assert_user_is_superuser();

SELECT _v.register_patch('027-pro', ARRAY['001-init', '002-roles', '003-patch', '004-realms', '005-updates', '006-split-realms', '007-split-partners', '008-utm', '009-roles', '010-utm', '011-fixes', '012-roles', '013-utmnew', '014-utmnew2', '015-utmnew3', '016-vip', '017-vip2', '018-roles', '019-vipmsg', '020-vip-lang', '021-free-telegram-ids', '022-push-messages', '023-vip-upgrade-notify']);

-- PRO state of a brigade, decided here and applied to the node by ckpro
-- (mirror of brigadier_vip / ckvip). Independent of 024-026 (ministry-api).
--   state: none | trial | paid | expired | cancelled
--   trial_until: end of the trial (state trial)
--   paid_until: end of the paid period (state paid); NULL = open-ended (manual proon without -until)
--   trial_used_at: set once when the brigade took its free period (trial or the VIP free month), never cleared
--   finalizer: true once the node reflects state/until (proon / prooff relayed)
CREATE TABLE IF NOT EXISTS :"schema_name".brigadier_pro (
        brigade_id                      uuid NOT NULL,
        state                           text NOT NULL DEFAULT 'none',
        trial_until                     timestamp without time zone DEFAULT NULL,
        paid_until                      timestamp without time zone DEFAULT NULL,
        trial_used_at                   timestamp without time zone DEFAULT NULL,
        finalizer                       boolean NOT NULL DEFAULT false,
        reason                          text NOT NULL DEFAULT '',
        update_time                     timestamp without time zone NOT NULL DEFAULT (NOW() AT TIME ZONE 'UTC'),
        FOREIGN KEY (brigade_id)        REFERENCES :"schema_name".brigadiers_ids (brigade_id),
        PRIMARY KEY (brigade_id)
);

CREATE INDEX IF NOT EXISTS brigadier_pro_state_idx ON :"schema_name".brigadier_pro (state);

DO $$
BEGIN
    CREATE TRIGGER brigadier_pro_update_time_trigger BEFORE INSERT OR UPDATE ON "head".brigadier_pro FOR EACH ROW EXECUTE PROCEDURE update_timestamp();
EXCEPTION
    WHEN duplicate_object THEN
        RAISE NOTICE 'Trigger brigadier_pro_update_time_trigger already exists. Ignoring...';
END$$;

-- Journal: 'trial' | 'paid' | 'end' | 'cancel' | 'node' | 'key', event_info is free text.
CREATE TABLE IF NOT EXISTS :"schema_name".brigadier_pro_actions (
        brigade_id                      uuid NOT NULL,
        event_time                      timestamp without time zone NOT NULL,
        event_name                      text NOT NULL,
        event_info                      text NOT NULL DEFAULT '',
        update_time                     timestamp without time zone NOT NULL DEFAULT (NOW() AT TIME ZONE 'UTC'),
        FOREIGN KEY (brigade_id)        REFERENCES :"schema_name".brigadiers_ids (brigade_id),
        PRIMARY KEY (brigade_id, event_time)
);

DO $$
BEGIN
    CREATE TRIGGER brigadier_pro_actions_update_time_trigger BEFORE INSERT OR UPDATE ON "head".brigadier_pro_actions FOR EACH ROW EXECUTE PROCEDURE update_timestamp();
EXCEPTION
    WHEN duplicate_object THEN
        RAISE NOTICE 'Trigger brigadier_pro_actions_update_time_trigger already exists. Ignoring...';
END$$;

-- One active trial per Telegram id (covered id, as in free_telegram_ids).
CREATE TABLE IF NOT EXISTS :"schema_name".pro_trial_claims (
        claim_id                        bigserial PRIMARY KEY,
        telegram_id                     bigint NOT NULL,
        brigade_id                      uuid NOT NULL,
        claimed_at                      timestamp without time zone NOT NULL DEFAULT (NOW() AT TIME ZONE 'UTC'),
        until                           timestamp without time zone NOT NULL,
        ended_at                        timestamp without time zone DEFAULT NULL,
        FOREIGN KEY (brigade_id)        REFERENCES :"schema_name".brigadiers_ids (brigade_id)
);

CREATE INDEX IF NOT EXISTS pro_trial_claims_telegram_idx ON :"schema_name".pro_trial_claims (telegram_id);
CREATE INDEX IF NOT EXISTS pro_trial_claims_brigade_idx ON :"schema_name".pro_trial_claims (brigade_id);

-- Socket keys of a PRO brigade: one row per partner good (good_id) of a PRO
-- product, synced from the partner's goods list by ckpro / proctl prokey -sync
-- (internal/prokeys); link = the partner's key page (good_content), vless / ss /
-- subscription decoded from it (internal/socketkey). Rows with good_id = ''
-- are links stored by hand (proctl prokey -link).
CREATE TABLE IF NOT EXISTS :"schema_name".brigadier_pro_keys (
        key_id                          bigserial PRIMARY KEY,
        brigade_id                      uuid NOT NULL,
        kind                            text NOT NULL DEFAULT 'basic',
        link                            text NOT NULL,
        note                            text NOT NULL DEFAULT '',
        good_id                         text NOT NULL DEFAULT '',
        product_id                      text NOT NULL DEFAULT '',
        expires_at                      timestamp without time zone DEFAULT NULL,
        vless                           text NOT NULL DEFAULT '',
        ss                              text NOT NULL DEFAULT '',
        subscription                    text NOT NULL DEFAULT '',
        synced_at                       timestamp without time zone DEFAULT NULL,
        issued_at                       timestamp without time zone NOT NULL DEFAULT (NOW() AT TIME ZONE 'UTC'),
        revoked_at                      timestamp without time zone DEFAULT NULL,
        FOREIGN KEY (brigade_id)        REFERENCES :"schema_name".brigadiers_ids (brigade_id)
);

CREATE INDEX IF NOT EXISTS brigadier_pro_keys_brigade_idx ON :"schema_name".brigadier_pro_keys (brigade_id);
CREATE UNIQUE INDEX IF NOT EXISTS brigadier_pro_keys_good_idx ON :"schema_name".brigadier_pro_keys (brigade_id, good_id) WHERE good_id <> '';

-- When the partner list of a brigade was last pulled (ckpro spaces the pulls).
CREATE TABLE IF NOT EXISTS :"schema_name".brigadier_pro_keys_sync (
        brigade_id                      uuid NOT NULL,
        synced_at                       timestamp without time zone NOT NULL DEFAULT (NOW() AT TIME ZONE 'UTC'),
        note                            text NOT NULL DEFAULT '',
        FOREIGN KEY (brigade_id)        REFERENCES :"schema_name".brigadiers_ids (brigade_id),
        PRIMARY KEY (brigade_id)
);

-- The PRO brigadier's chat (covered Telegram id, as in free_telegram_ids and
-- vip_telegram_ids). Written by protrial at the claim; readpush delivers the
-- pro.* pushes through it. Kept apart from free_telegram_ids so the free
-- lifecycle (ckfree) never sees PRO brigades there.
CREATE TABLE IF NOT EXISTS :"schema_name".pro_telegram_ids (
        brigade_id                      uuid NOT NULL,
        telegram_id                     bigint NOT NULL,
        lang                            text NOT NULL DEFAULT 'ru',
        update_time                     timestamp without time zone NOT NULL DEFAULT (NOW() AT TIME ZONE 'UTC'),
        FOREIGN KEY (brigade_id)        REFERENCES :"schema_name".brigadiers_ids (brigade_id),
        PRIMARY KEY (brigade_id)
);

CREATE INDEX IF NOT EXISTS pro_telegram_ids_telegram_idx ON :"schema_name".pro_telegram_ids (telegram_id);

GRANT
        SELECT,UPDATE,INSERT,DELETE
ON
        :"schema_name".brigadier_pro,
        :"schema_name".brigadier_pro_actions,
        :"schema_name".pro_trial_claims,
        :"schema_name".brigadier_pro_keys,
        :"schema_name".brigadier_pro_keys_sync,
        :"schema_name".pro_telegram_ids
TO
        :"head_vpnapi_dbuser";

GRANT
        USAGE, SELECT
ON SEQUENCE
        :"schema_name".pro_trial_claims_claim_id_seq,
        :"schema_name".brigadier_pro_keys_key_id_seq
TO
        :"head_vpnapi_dbuser";

COMMIT;
