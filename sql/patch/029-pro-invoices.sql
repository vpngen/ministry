BEGIN;

SELECT _v.assert_user_is_superuser();

SELECT _v.register_patch('029-pro-invoices', ARRAY['022-push-messages', '027-pro', '028-pro-cards']);

-- The PRO ledger (PRO_STATE_TRIAL.md decisions 34-36, 41; built 2026-12-22).
--
-- pro_invoices: one invoice per brigade and billing period end. Issued by
-- ckpro when a paid period ends without a renewal (status open, push
-- pro.invoice), or by the billing feed when a renewal arrives (the ended
-- period, status paid at once) and when a brigade becomes paid (kind start:
-- the first subscription month, status paid). Lines mirror the keydesk's
-- estimate (keydesk/proinvoice.go): the subscription in full, every key
-- beyond the included set for the days it lived inside the period, a day
-- being the monthly price over the days of the month; a key the brigadier
-- switched off counts up to revoked_at.
--   kind:   period (the month that ended) | start (the first paid month)
--   status: open | paid | void
CREATE TABLE IF NOT EXISTS :"schema_name".pro_invoices (
        invoice_id          bigserial PRIMARY KEY,
        brigade_id          uuid NOT NULL,
        kind                text NOT NULL DEFAULT 'period',
        period_start        timestamp without time zone NOT NULL,
        period_end          timestamp without time zone NOT NULL,
        issued_at           timestamp without time zone NOT NULL DEFAULT (NOW() AT TIME ZONE 'UTC'),
        subscription_cents  bigint NOT NULL DEFAULT 0,
        keys_cents          bigint NOT NULL DEFAULT 0,
        total_cents         bigint NOT NULL DEFAULT 0,
        currency            text NOT NULL DEFAULT 'EUR',
        status              text NOT NULL DEFAULT 'open',
        paid_at             timestamp without time zone DEFAULT NULL,
        payment_ref         text NOT NULL DEFAULT '',
        note                text NOT NULL DEFAULT '',
        FOREIGN KEY (brigade_id)        REFERENCES :"schema_name".brigadiers_ids (brigade_id),
        UNIQUE (brigade_id, period_end)
);

CREATE INDEX IF NOT EXISTS pro_invoices_brigade_idx ON :"schema_name".pro_invoices (brigade_id, period_end DESC);
CREATE INDEX IF NOT EXISTS pro_invoices_status_idx ON :"schema_name".pro_invoices (status);

CREATE TABLE IF NOT EXISTS :"schema_name".pro_invoice_lines (
        line_id             bigserial PRIMARY KEY,
        invoice_id          bigint NOT NULL REFERENCES :"schema_name".pro_invoices (invoice_id) ON DELETE CASCADE,
        kind                text NOT NULL,                 -- subscription | key
        variant             text NOT NULL DEFAULT '',      -- first_month | month | basic | unlim
        key_id              bigint DEFAULT NULL,           -- head.brigadier_pro_keys.key_id
        good_id             text NOT NULL DEFAULT '',
        days                integer NOT NULL DEFAULT 0,
        period_days         integer NOT NULL DEFAULT 0,
        cents               bigint NOT NULL DEFAULT 0,
        started_at          timestamp without time zone DEFAULT NULL,
        ended_at            timestamp without time zone DEFAULT NULL
);

CREATE INDEX IF NOT EXISTS pro_invoice_lines_invoice_idx ON :"schema_name".pro_invoice_lines (invoice_id);

-- Payments as the ministry learns of them: the partner's billing feed (a
-- subscription good appeared or moved its expiry; the amount is the
-- product's, not in the feed: NULL), a hand entry (proctl invoice -paid),
-- later Stripe. An invoice is paid when a payment is matched to it.
CREATE TABLE IF NOT EXISTS :"schema_name".pro_payments (
        payment_id          bigserial PRIMARY KEY,
        brigade_id          uuid NOT NULL,
        invoice_id          bigint DEFAULT NULL REFERENCES :"schema_name".pro_invoices (invoice_id),
        amount_cents        bigint DEFAULT NULL,
        currency            text NOT NULL DEFAULT 'EUR',
        source              text NOT NULL,                 -- billing | manual | stripe
        ref                 text NOT NULL DEFAULT '',
        paid_at             timestamp without time zone NOT NULL DEFAULT (NOW() AT TIME ZONE 'UTC'),
        note                text NOT NULL DEFAULT '',
        FOREIGN KEY (brigade_id)        REFERENCES :"schema_name".brigadiers_ids (brigade_id)
);

CREATE INDEX IF NOT EXISTS pro_payments_brigade_idx ON :"schema_name".pro_payments (brigade_id, paid_at DESC);

COMMIT;
