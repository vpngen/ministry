BEGIN;

SELECT _v.assert_user_is_superuser();

SELECT _v.register_patch('032-pro-credit', ARRAY['029-pro-invoices']);

-- The «VIP bank» (Yusup, 2026-12-25; PRO_STATE_TRIAL.md row 47): money a
-- brigade has with us that is not a payment. Today it is the prepaid VIP
-- time a VIP brigade still had when it switched to PRO (protrial writes it:
-- the days left to brigadier_vip.vip_expire, a 30-day month at
-- PRO_VIP_CREDIT_CENTS, default 10 EUR), or a hand grant (proctl credit).
-- ckpro's period invoices spend it (internal/proledger.ApplyCredits): the
-- subscription line is covered only when the balance covers it whole - the
-- pay button sells whole months and nothing else until Stripe - and the rest
-- of the balance covers the key lines; the uncovered part is due and goes
-- out as pro.invoice (no credit touched) or pro.invoice_credit (some credit
-- taken); an invoice covered in full is paid by credit, the paid period moves
-- a month on and the push is pro.invoice_covered.
--   source: vip | manual
CREATE TABLE IF NOT EXISTS :"schema_name".pro_credits (
        credit_id           bigserial PRIMARY KEY,
        brigade_id          uuid NOT NULL,
        source              text NOT NULL,
        total_cents         bigint NOT NULL,
        left_cents          bigint NOT NULL,
        currency            text NOT NULL DEFAULT 'EUR',
        granted_at          timestamp without time zone NOT NULL DEFAULT (NOW() AT TIME ZONE 'UTC'),
        note                text NOT NULL DEFAULT '',
        FOREIGN KEY (brigade_id)        REFERENCES :"schema_name".brigadiers_ids (brigade_id),
        CHECK (total_cents >= 0 AND left_cents >= 0 AND left_cents <= total_cents)
);

CREATE INDEX IF NOT EXISTS pro_credits_brigade_idx ON :"schema_name".pro_credits (brigade_id, granted_at);

-- One row per credit and invoice it was spent on.
CREATE TABLE IF NOT EXISTS :"schema_name".pro_credit_uses (
        use_id              bigserial PRIMARY KEY,
        credit_id           bigint NOT NULL REFERENCES :"schema_name".pro_credits (credit_id),
        invoice_id          bigint NOT NULL REFERENCES :"schema_name".pro_invoices (invoice_id) ON DELETE CASCADE,
        cents               bigint NOT NULL,
        used_at             timestamp without time zone NOT NULL DEFAULT (NOW() AT TIME ZONE 'UTC'),
        note                text NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS pro_credit_uses_invoice_idx ON :"schema_name".pro_credit_uses (invoice_id);

-- What credit covered of the invoice; due = total_cents - credit_cents.
ALTER TABLE :"schema_name".pro_invoices ADD COLUMN IF NOT EXISTS credit_cents bigint NOT NULL DEFAULT 0;

GRANT
        SELECT,UPDATE,INSERT,DELETE
ON
        :"schema_name".pro_credits,
        :"schema_name".pro_credit_uses
TO
        :"head_vpnapi_dbuser";

GRANT
        USAGE,SELECT,UPDATE
ON SEQUENCE
        :"schema_name".pro_credits_credit_id_seq,
        :"schema_name".pro_credit_uses_use_id_seq
TO
        :"head_vpnapi_dbuser";

COMMIT;
