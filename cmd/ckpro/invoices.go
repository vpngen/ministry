package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/vpngen/ministry/internal/proledger"
	"github.com/vpngen/ministry/internal/prostate"
)

// Step 7 (PRO_STATE_TRIAL.md decisions 34-36, 41, 47; internal/proledger): a
// paid month that ended without a renewal gets its invoice: the next
// subscription month plus the keys beyond the included set for the days they
// lived in the month that ended. The brigade's credit (the «VIP bank»,
// credit.go) is spent on it first: whole subscription months, then key
// lines. What is due goes out as the push pro.invoice (no credit touched) or
// pro.invoice_credit (a part covered), status open; a renewal arriving later
// settles it (billing.go through probill). An invoice covered in full is
// paid by credit, the paid period moves a month on (prostate.SetPaid, the
// node learns it through the relay) and the push is pro.invoice_covered.
// Periods older than invoiceWindowDays are not invoiced after the fact (the
// first run on a live base would otherwise bill months nobody expects).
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
		id, created, covered, err := issuePeriodInvoice(ctx, db, p.brigade, p.until, now, prices)
		if err != nil {
			return fmt.Errorf("brigade %s: %w", p.brigade, err)
		}

		if created && !silent {
			fmt.Fprintf(os.Stderr, "%s: invoice %d issued: brigade %s, period to %s%s\n", LogTag, id, p.brigade, p.until.Format("2006-01-02"), covered)
		}
	}

	return nil
}

// issuePeriodInvoice - the invoice of the month ending at periodEnd, in one
// transaction: open with its push, or paid by credit with the paid period
// moved a month on. The string says what the log line should add.
func issuePeriodInvoice(ctx context.Context, db *pgxpool.Pool, brigadeID uuid.UUID, periodEnd, now time.Time, prices proledger.Prices) (int64, bool, string, error) {
	id, created, covered, err := issuePeriodInvoiceTx(ctx, db, brigadeID, periodEnd, now, prices)
	if err != nil {
		return 0, false, "", err
	}

	if !created {
		return id, false, "", nil
	}

	if covered {
		return id, true, ", covered by credit, paid period moved to " + periodEnd.UTC().AddDate(0, 1, 0).Format("2006-01-02"), nil
	}

	return id, true, "", nil
}

func issuePeriodInvoiceTx(ctx context.Context, db *pgxpool.Pool, brigadeID uuid.UUID, periodEnd, now time.Time, prices proledger.Prices) (int64, bool, bool, error) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return 0, false, false, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)

	keys, err := proledger.LoadKeys(ctx, tx, brigadeID)
	if err != nil {
		return 0, false, false, err
	}

	inv := proledger.Compute(brigadeID, proledger.KindPeriod, periodEnd.AddDate(0, -1, 0), periodEnd,
		prices.SubscriptionCents, proledger.VariantMonth, keys, prices, false)

	credits, err := proledger.OpenCredits(ctx, tx, brigadeID)
	if err != nil {
		return 0, false, false, err
	}

	proledger.ApplyCredits(&inv, credits)

	status, source, ref := proledger.StatusOpen, "", ""
	if inv.Covered() {
		status, source = proledger.StatusPaid, proledger.SourceCredit
		ref = fmt.Sprintf("credit %s, balance left %s", proledger.Amount(inv.CreditCents), proledger.Amount(inv.CreditLeftCents))
	}

	id, created, err := proledger.Issue(ctx, tx, inv, now, status, source, ref)
	if err != nil {
		return 0, false, false, err
	}

	if created && inv.Covered() {
		next := pgtype.Timestamp{Time: periodEnd.UTC().AddDate(0, 1, 0), Valid: true}
		info := fmt.Sprintf("invoice %d of the month to %s covered by credit %s, balance left %s", id, periodEnd.Format("2006-01-02"),
			proledger.Amount(inv.CreditCents), proledger.Amount(inv.CreditLeftCents))

		if _, err := prostate.SetPaid(ctx, tx, brigadeID, next, "credit", info); err != nil {
			return 0, false, false, fmt.Errorf("extend paid period: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, false, false, fmt.Errorf("commit: %w", err)
	}

	return id, created, inv.Covered(), nil
}
