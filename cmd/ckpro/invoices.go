package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/vpngen/ministry/internal/proledger"
)

// Step 7 (PRO_STATE_TRIAL.md decisions 34-36, 41; internal/proledger): a
// paid month that ended without a renewal gets its invoice, status open,
// and the brigadier the push pro.invoice (amount, period, key count): the
// next subscription month plus the keys beyond the included set for the days
// they lived in the month that ended. A renewal arriving later settles it
// (billing.go through probill). Periods older than invoiceWindowDays are not
// invoiced after the fact (the first run on a live base would otherwise bill
// months nobody expects).
const invoiceWindowDays = 40

// paid periods that ended (state paid, or expired over an unpaid month) and have no invoice yet
const sqlPeriodsEnded = `
SELECT bp.brigade_id, bp.paid_until
FROM head.brigadier_pro bp
LEFT JOIN head.deleted_brigadiers d ON d.brigade_id = bp.brigade_id
LEFT JOIN head.pro_invoices i ON i.brigade_id = bp.brigade_id AND i.period_end = bp.paid_until
WHERE bp.state IN ('paid', 'expired')
  AND bp.paid_until IS NOT NULL
  AND bp.paid_until <= $1::timestamp
  AND bp.paid_until > $1::timestamp - $2::int * INTERVAL '1 DAY'
  AND d.brigade_id IS NULL
  AND i.invoice_id IS NULL
ORDER BY bp.paid_until
`

func issueInvoices(ctx context.Context, db *pgxpool.Pool, now time.Time, prices proledger.Prices, silent bool) error {
	rows, err := db.Query(ctx, sqlPeriodsEnded, now, invoiceWindowDays)
	if err != nil {
		return fmt.Errorf("periods ended: %w", err)
	}

	type ended struct {
		brigade uuid.UUID
		until   time.Time
	}

	periods, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (ended, error) {
		var e ended

		err := r.Scan(&e.brigade, &e.until)

		return e, err
	})
	if err != nil {
		return fmt.Errorf("periods ended: %w", err)
	}

	for _, p := range periods {
		id, created, err := issuePeriodInvoice(ctx, db, p.brigade, p.until, now, prices)
		if err != nil {
			return fmt.Errorf("brigade %s: %w", p.brigade, err)
		}

		if created && !silent {
			fmt.Fprintf(os.Stderr, "%s: invoice %d issued: brigade %s, period to %s\n", LogTag, id, p.brigade, p.until.Format("2006-01-02"))
		}
	}

	return nil
}

// issuePeriodInvoice - the invoice of the month ending at periodEnd, status
// open with the push, in one transaction.
func issuePeriodInvoice(ctx context.Context, db *pgxpool.Pool, brigadeID uuid.UUID, periodEnd, now time.Time, prices proledger.Prices) (int64, bool, error) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return 0, false, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)

	keys, err := proledger.LoadKeys(ctx, tx, brigadeID)
	if err != nil {
		return 0, false, err
	}

	inv := proledger.Compute(brigadeID, proledger.KindPeriod, periodEnd.AddDate(0, -1, 0), periodEnd,
		prices.SubscriptionCents, proledger.VariantMonth, keys, prices, false)

	id, created, err := proledger.Issue(ctx, tx, inv, now, proledger.StatusOpen, "", "")
	if err != nil {
		return 0, false, err
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, false, fmt.Errorf("commit: %w", err)
	}

	return id, created, nil
}
