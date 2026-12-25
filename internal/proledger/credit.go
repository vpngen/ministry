package proledger

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// Credits - the «VIP bank» (patch 032-pro-credit, PRO_STATE_TRIAL.md row 47):
// money a brigade has with us that is not a payment. Today a credit comes
// from the prepaid VIP time a VIP brigade still had when it switched to PRO
// (protrial writes it at the claim), or from a hand grant (proctl credit).
// ckpro's period invoices spend it through ApplyCredits: the subscription
// line is covered only when the balance covers it whole - the pay button
// sells whole months and nothing else until Stripe - and the rest of the
// balance covers the key lines. What is not covered is due; an invoice
// covered in full is paid by credit and the paid period moves a month on.
const (
	LineCredit = "credit" // the negative line of an invoice: what credit covered

	SourceCredit = "credit" // payments.source of an invoice settled by credit

	CreditSourceVIP    = "vip"
	CreditSourceManual = "manual"

	// EventInvoiceCredit - an open invoice where credit covered a part
	// (stage push_pro_invoice_credit); EventInvoiceCovered - nothing is due
	// (stage push_pro_invoice_covered). EventInvoice stays for invoices
	// that touched no credit.
	EventInvoiceCredit  = "pro.invoice_credit"
	EventInvoiceCovered = "pro.invoice_covered"
)

// Credit - a row of head.pro_credits.
type Credit struct {
	CreditID   int64
	BrigadeID  uuid.UUID
	Source     string
	TotalCents int64
	LeftCents  int64
	GrantedAt  time.Time
	Note       string
}

// CreditUse - what an invoice takes from one credit (Issue writes it).
type CreditUse struct {
	CreditID int64
	Cents    int64
}

// CreditUseRow - a stored use, for the listings.
type CreditUseRow struct {
	UseID     int64
	CreditID  int64
	InvoiceID int64
	Cents     int64
	UsedAt    time.Time
	Note      string
}

const (
	sqlInsertCredit = `
INSERT INTO head.pro_credits (brigade_id, source, total_cents, left_cents, granted_at, note)
VALUES ($1, $2, $3, $3, $4, $5)
RETURNING credit_id
`
	sqlOpenCredits = `
SELECT credit_id, brigade_id, source, total_cents, left_cents, granted_at, note
FROM head.pro_credits
WHERE brigade_id = $1 AND left_cents > 0
ORDER BY granted_at, credit_id
FOR UPDATE
`
	sqlListCredits = `
SELECT credit_id, brigade_id, source, total_cents, left_cents, granted_at, note
FROM head.pro_credits
WHERE brigade_id = $1
ORDER BY granted_at DESC, credit_id DESC
`
	sqlSpendCredit = `
UPDATE head.pro_credits
SET left_cents = left_cents - $2
WHERE credit_id = $1 AND left_cents >= $2
`
	sqlInsertCreditUse = `
INSERT INTO head.pro_credit_uses (credit_id, invoice_id, cents, used_at, note)
VALUES ($1, $2, $3, $4, $5)
`
	sqlListCreditUses = `
SELECT u.use_id, u.credit_id, u.invoice_id, u.cents, u.used_at, u.note
FROM head.pro_credit_uses u
JOIN head.pro_credits c ON c.credit_id = u.credit_id
WHERE c.brigade_id = $1
ORDER BY u.used_at DESC, u.use_id DESC
`
	sqlZeroCredit = `
UPDATE head.pro_credits
SET left_cents = 0, note = CASE WHEN note = '' THEN $2::text ELSE note || ' | ' || $2::text END
WHERE credit_id = $1 AND left_cents > 0
RETURNING brigade_id
`
	sqlVIPPrepaidUntil = `
SELECT vip_expire
FROM head.brigadier_vip
WHERE brigade_id = $1
`
)

// ErrCreditNotFound - no such credit with a balance.
var ErrCreditNotFound = errors.New("no such credit with a balance")

// Grant writes a credit of cents for the brigade and returns its id.
func Grant(ctx context.Context, q Querier, brigadeID uuid.UUID, source string, cents int64, grantedAt time.Time, note string) (int64, error) {
	if cents <= 0 {
		return 0, fmt.Errorf("credit of %d cents: nothing to grant", cents)
	}

	var id int64
	if err := q.QueryRow(ctx, sqlInsertCredit, brigadeID, source, cents, grantedAt.UTC(), note).Scan(&id); err != nil {
		return 0, fmt.Errorf("insert credit: %w", err)
	}

	return id, nil
}

// OpenCredits - the brigade's credits with a balance, oldest first, locked
// for the caller's transaction (ApplyCredits + Issue spend them).
func OpenCredits(ctx context.Context, q Querier, brigadeID uuid.UUID) ([]Credit, error) {
	rows, err := q.Query(ctx, sqlOpenCredits, brigadeID)
	if err != nil {
		return nil, fmt.Errorf("open credits: %w", err)
	}

	return pgx.CollectRows(rows, scanCredit)
}

// Credits - every credit of the brigade, newest first.
func Credits(ctx context.Context, q Querier, brigadeID uuid.UUID) ([]Credit, error) {
	rows, err := q.Query(ctx, sqlListCredits, brigadeID)
	if err != nil {
		return nil, fmt.Errorf("credits: %w", err)
	}

	return pgx.CollectRows(rows, scanCredit)
}

func scanCredit(r pgx.CollectableRow) (Credit, error) {
	var c Credit

	err := r.Scan(&c.CreditID, &c.BrigadeID, &c.Source, &c.TotalCents, &c.LeftCents, &c.GrantedAt, &c.Note)

	return c, err
}

// CreditUses - the brigade's spent credit, newest first.
func CreditUses(ctx context.Context, q Querier, brigadeID uuid.UUID) ([]CreditUseRow, error) {
	rows, err := q.Query(ctx, sqlListCreditUses, brigadeID)
	if err != nil {
		return nil, fmt.Errorf("credit uses: %w", err)
	}

	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (CreditUseRow, error) {
		var u CreditUseRow

		err := r.Scan(&u.UseID, &u.CreditID, &u.InvoiceID, &u.Cents, &u.UsedAt, &u.Note)

		return u, err
	})
}

// ZeroCredit writes a credit's balance off by hand.
func ZeroCredit(ctx context.Context, q Querier, creditID int64, note string) error {
	var brigadeID uuid.UUID

	switch err := q.QueryRow(ctx, sqlZeroCredit, creditID, note).Scan(&brigadeID); {
	case errors.Is(err, pgx.ErrNoRows):
		return fmt.Errorf("credit %d: %w", creditID, ErrCreditNotFound)
	case err != nil:
		return fmt.Errorf("credit %d: %w", creditID, err)
	}

	return nil
}

// Balance - the sum of what is left on the credits.
func Balance(credits []Credit) int64 {
	var sum int64
	for _, c := range credits {
		sum += c.LeftCents
	}

	return sum
}

// Covered reports an invoice settled by credit alone.
func (inv Invoice) Covered() bool { return inv.CreditCents > 0 && inv.DueCents == 0 }

// ApplyCredits spends the credits on the invoice, in memory: the subscription
// line in full when the balance covers it whole (never a part of it: a part
// of a month cannot be paid with the pay button), then the key lines up to
// what is left; the uses are taken oldest credit first. It sets CreditCents,
// DueCents, CreditLeftCents and CreditUses and appends the credit line;
// Issue writes the uses when it stores the invoice. Nothing happens without
// a balance or an amount.
func ApplyCredits(inv *Invoice, credits []Credit) {
	balance := Balance(credits)

	inv.CreditUses = nil
	inv.CreditCents = 0
	inv.DueCents = inv.TotalCents
	inv.CreditLeftCents = balance

	if balance <= 0 || inv.TotalCents <= 0 {
		return
	}

	var applied int64

	if inv.SubscriptionCents > 0 && balance >= inv.SubscriptionCents {
		applied = inv.SubscriptionCents
	}

	if rest := balance - applied; rest > 0 && inv.KeysCents > 0 {
		if rest > inv.KeysCents {
			rest = inv.KeysCents
		}

		applied += rest
	}

	if applied <= 0 {
		return
	}

	left, variant := applied, ""

	for _, c := range credits {
		if left == 0 {
			break
		}

		take := c.LeftCents
		if take > left {
			take = left
		}

		if take <= 0 {
			continue
		}

		if variant == "" {
			variant = c.Source
		}

		inv.CreditUses = append(inv.CreditUses, CreditUse{CreditID: c.CreditID, Cents: take})
		left -= take
	}

	inv.Lines = append(inv.Lines, Line{Kind: LineCredit, Variant: variant, Cents: -applied})
	inv.CreditCents = applied
	inv.DueCents = inv.TotalCents - applied
	inv.CreditLeftCents = balance - applied
}

// VIPPrepaidUntil - the brigade's VIP expiry as the VIP feed keeps it (zero
// when the brigade has no VIP row or no date).
func VIPPrepaidUntil(ctx context.Context, q Querier, brigadeID uuid.UUID) (time.Time, error) {
	var until pgtype.Timestamp

	switch err := q.QueryRow(ctx, sqlVIPPrepaidUntil, brigadeID).Scan(&until); {
	case errors.Is(err, pgx.ErrNoRows):
		return time.Time{}, nil
	case err != nil:
		return time.Time{}, fmt.Errorf("vip expire: %w", err)
	}

	if !until.Valid {
		return time.Time{}, nil
	}

	return until.Time.UTC(), nil
}

// VIPCreditDays - the prepaid VIP days left at the switch (whole days,
// rounded up; nothing for the past).
func VIPCreditDays(now, vipUntil time.Time) int {
	if vipUntil.IsZero() {
		return 0
	}

	return ceilDays(vipUntil.Sub(now))
}

// VIPCreditCents - the «VIP bank» of a VIP brigade switching to PRO: the
// prepaid days left, a 30-day month at perMonth cents (Yusup, 2026-12-25:
// «each month counts as 10 EUR»), rounded to the cent.
func VIPCreditCents(now, vipUntil time.Time, perMonth int64) int64 {
	days := VIPCreditDays(now, vipUntil)
	if days <= 0 || perMonth <= 0 {
		return 0
	}

	return (perMonth*int64(days) + 15) / 30
}
