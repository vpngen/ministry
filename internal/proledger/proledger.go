// Package proledger is the ministry's PRO ledger (PRO_STATE_TRIAL.md decisions
// 34-36 and 41, patch 029-pro-invoices): invoices per billing period with the
// subscription and every extra key for the days it lived, and the payments
// that settle them. The arithmetic is the keydesk estimate's
// (keydesk/proinvoice.go), so the node's figures and the ministry's agree:
// a day costs the monthly key price over the days of the month that ends at
// the period end, the issue day counts, a key the brigadier switched off
// counts up to revoked_at, the included keys cost nothing.
package proledger

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Kinds of invoices, lines, variants and statuses.
const (
	KindPeriod = "period" // the paid month that ended: next subscription + the keys of the month
	KindStart  = "start"  // the first paid month, written when the payment arrives

	LineSubscription = "subscription"
	LineKey          = "key"

	VariantMonth      = "month"
	VariantFirstMonth = "first_month"

	StatusOpen = "open"
	StatusPaid = "paid"
	StatusVoid = "void"

	SourceBilling = "billing"
	SourceManual  = "manual"

	// EventInvoice is the push of an open invoice that touched no credit (the
	// bot renders stage push_pro_invoice with the vars below; credit.go has
	// the two other invoice events).
	EventInvoice = "pro.invoice"

	KindBasic = "basic"
	KindUnlim = "unlim"
)

// Prices - the price list, the same knobs the keydesk reads.
type Prices struct {
	SubscriptionCents int64
	FirstMonthCents   int64
	ExtraBasicCents   int64
	ExtraUnlimCents   int64
	IncludedKeys      int
	IncludedKind      string
}

// DefaultPrices - decisions 24, 37, 38: 20 EUR a month, 10 EUR the first
// paid month, extra Basic 2 EUR, extra Unlim 4 EUR, three Unlim included.
func DefaultPrices() Prices {
	return Prices{SubscriptionCents: 2000, FirstMonthCents: 1000, ExtraBasicCents: 200, ExtraUnlimCents: 400, IncludedKeys: 3, IncludedKind: KindUnlim}
}

// PricesFromEnv reads PRO_SUBSCRIPTION_CENTS, PRO_FIRST_MONTH_CENTS,
// PRO_EXTRA_BASIC_CENTS, PRO_EXTRA_UNLIM_CENTS, PRO_INCLUDED_KEYS and
// PRO_INCLUDED_KIND over the defaults.
func PricesFromEnv(getenv func(string) string) (Prices, error) {
	p := DefaultPrices()

	for _, k := range []struct {
		env string
		dst *int64
	}{
		{"PRO_SUBSCRIPTION_CENTS", &p.SubscriptionCents},
		{"PRO_FIRST_MONTH_CENTS", &p.FirstMonthCents},
		{"PRO_EXTRA_BASIC_CENTS", &p.ExtraBasicCents},
		{"PRO_EXTRA_UNLIM_CENTS", &p.ExtraUnlimCents},
	} {
		v := strings.TrimSpace(getenv(k.env))
		if v == "" {
			continue
		}

		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			return p, fmt.Errorf("%s %q: not a non-negative integer", k.env, v)
		}

		*k.dst = n
	}

	if v := strings.TrimSpace(getenv("PRO_INCLUDED_KEYS")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return p, fmt.Errorf("PRO_INCLUDED_KEYS %q: not a non-negative integer", v)
		}

		p.IncludedKeys = n
	}

	if v := strings.ToLower(strings.TrimSpace(getenv("PRO_INCLUDED_KIND"))); v != "" {
		if v != KindBasic && v != KindUnlim {
			return p, fmt.Errorf("PRO_INCLUDED_KIND %q: want basic or unlim", v)
		}

		p.IncludedKind = v
	}

	return p, nil
}

// ExtraCents - the monthly price of an extra key of the kind (unknown = Basic).
func (p Prices) ExtraCents(kind string) int64 {
	if kind == KindUnlim {
		return p.ExtraUnlimCents
	}

	return p.ExtraBasicCents
}

// KeyRow - a stored key as the ledger needs it (head.brigadier_pro_keys).
type KeyRow struct {
	KeyID     int64
	GoodID    string
	Kind      string
	IssuedAt  time.Time
	RevokedAt time.Time // zero = alive
}

// Line of an invoice.
type Line struct {
	Kind       string
	Variant    string
	KeyID      int64
	GoodID     string
	Days       int
	PeriodDays int
	Cents      int64
	StartedAt  time.Time
	EndedAt    time.Time
}

// Invoice - what Compute builds and Issue stores.
type Invoice struct {
	BrigadeID         uuid.UUID
	Kind              string
	PeriodStart       time.Time
	PeriodEnd         time.Time
	Lines             []Line
	SubscriptionCents int64
	KeysCents         int64
	TotalCents        int64
	Keys              int // key lines
	// Credit (credit.go): what ApplyCredits took, what is due after it, the
	// balance left, and the uses Issue writes. Without credits DueCents is
	// TotalCents.
	CreditCents     int64
	DueCents        int64
	CreditLeftCents int64
	CreditUses      []CreditUse
}

// Compute builds the invoice of a period: the subscription line (cents and
// variant as the caller decides: the next month, or the first paid month)
// plus one line per key beyond the included set for the days it lived inside
// [periodStart, periodEnd), out of the days of the month ending at periodEnd.
// keysFree zeroes the key lines (a trial period). A key switched off before
// the period, or issued after it, has no line.
func Compute(brigadeID uuid.UUID, kind string, periodStart, periodEnd time.Time, subscriptionCents int64, subscriptionVariant string,
	keys []KeyRow, prices Prices, keysFree bool,
) Invoice {
	periodStart, periodEnd = periodStart.UTC(), periodEnd.UTC()

	monthDays := ceilDays(periodEnd.Sub(periodEnd.AddDate(0, -1, 0)))
	if monthDays < 1 {
		monthDays = 30
	}

	inv := Invoice{BrigadeID: brigadeID, Kind: kind, PeriodStart: periodStart, PeriodEnd: periodEnd, SubscriptionCents: subscriptionCents}
	inv.Lines = append(inv.Lines, Line{Kind: LineSubscription, Variant: subscriptionVariant, Cents: subscriptionCents, PeriodDays: monthDays})

	sorted := append([]KeyRow(nil), keys...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if !sorted[i].IssuedAt.Equal(sorted[j].IssuedAt) {
			return sorted[i].IssuedAt.Before(sorted[j].IssuedAt)
		}

		return sorted[i].KeyID < sorted[j].KeyID
	})

	included := 0

	for _, k := range sorted {
		if k.Kind == prices.IncludedKind && included < prices.IncludedKeys {
			included++

			continue
		}

		start := k.IssuedAt.UTC()
		if start.Before(periodStart) {
			start = periodStart
		}

		end := periodEnd
		if !k.RevokedAt.IsZero() && k.RevokedAt.UTC().Before(end) {
			end = k.RevokedAt.UTC()
		}

		if !end.After(start) {
			continue
		}

		days := ceilDays(end.Sub(start))
		if days > monthDays {
			days = monthDays
		}

		cents := prorate(prices.ExtraCents(k.Kind), days, monthDays)
		if keysFree {
			cents = 0
		}

		line := Line{Kind: LineKey, Variant: k.Kind, KeyID: k.KeyID, GoodID: k.GoodID, Days: days, PeriodDays: monthDays, Cents: cents, StartedAt: start}
		if !k.RevokedAt.IsZero() && k.RevokedAt.UTC().Before(periodEnd) {
			line.EndedAt = k.RevokedAt.UTC()
		}

		inv.Lines = append(inv.Lines, line)
		inv.KeysCents += cents
		inv.Keys++
	}

	inv.TotalCents = inv.SubscriptionCents + inv.KeysCents
	inv.DueCents = inv.TotalCents

	return inv
}

// ceilDays - whole days in d, rounded up; nothing for the past.
func ceilDays(d time.Duration) int {
	if d <= 0 {
		return 0
	}

	return int((d + 24*time.Hour - 1) / (24 * time.Hour))
}

// prorate - cents for days out of periodDays, rounded to the nearest cent.
func prorate(cents int64, days, periodDays int) int64 {
	if periodDays <= 0 || days <= 0 {
		return 0
	}

	if days >= periodDays {
		return cents
	}

	return (cents*int64(days) + int64(periodDays)/2) / int64(periodDays)
}

// Amount renders cents as the pushes show them: "23,35 €".
func Amount(cents int64) string {
	sign := ""
	if cents < 0 {
		sign, cents = "-", -cents
	}

	return fmt.Sprintf("%s%d,%02d €", sign, cents/100, cents%100)
}

const (
	sqlLoadKeys = `
SELECT key_id, good_id, kind, issued_at, revoked_at
FROM head.brigadier_pro_keys
WHERE brigade_id = $1 AND good_id <> ''
ORDER BY issued_at, key_id
`
	sqlInsertInvoice = `
INSERT INTO head.pro_invoices (brigade_id, kind, period_start, period_end, issued_at, subscription_cents, keys_cents, total_cents, status, paid_at, payment_ref, note, credit_cents)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
ON CONFLICT (brigade_id, period_end) DO NOTHING
RETURNING invoice_id
`
	sqlInsertLine = `
INSERT INTO head.pro_invoice_lines (invoice_id, kind, variant, key_id, good_id, days, period_days, cents, started_at, ended_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
`
	sqlQueuePush = `
INSERT INTO head.push_messages (brigade_id, event_type, vars)
VALUES ($1, $2, $3)
ON CONFLICT (brigade_id, event_type) DO UPDATE SET vars = EXCLUDED.vars, sent_at = NULL
`
	sqlMarkPaid = `
UPDATE head.pro_invoices
SET status = 'paid', paid_at = $3::timestamp, payment_ref = CASE WHEN payment_ref = '' THEN $4::text ELSE payment_ref || ' | ' || $4::text END
WHERE brigade_id = $1 AND status = 'open' AND period_end <= $2::timestamp
RETURNING invoice_id
`
	sqlMarkPaidOne = `
UPDATE head.pro_invoices
SET status = 'paid', paid_at = $2::timestamp, payment_ref = CASE WHEN payment_ref = '' THEN $3::text ELSE payment_ref || ' | ' || $3::text END
WHERE invoice_id = $1 AND status = 'open'
RETURNING brigade_id
`
	sqlVoid = `
UPDATE head.pro_invoices
SET status = 'void', note = CASE WHEN note = '' THEN $2::text ELSE note || ' | ' || $2::text END
WHERE invoice_id = $1 AND status = 'open'
RETURNING brigade_id
`
	sqlInsertPayment = `
INSERT INTO head.pro_payments (brigade_id, invoice_id, amount_cents, source, ref, paid_at, note)
VALUES ($1, $2, $3, $4, $5, $6, $7)
`
	sqlListInvoices = `
SELECT invoice_id, kind, period_start, period_end, issued_at, subscription_cents, keys_cents, total_cents, currency, status, paid_at, payment_ref, note, credit_cents
FROM head.pro_invoices
WHERE brigade_id = $1
ORDER BY period_end DESC
`
	sqlListLines = `
SELECT kind, variant, COALESCE(key_id, 0), good_id, days, period_days, cents, started_at, ended_at
FROM head.pro_invoice_lines
WHERE invoice_id = $1
ORDER BY line_id
`
	sqlListPayments = `
SELECT payment_id, COALESCE(invoice_id, 0), amount_cents, currency, source, ref, paid_at, note
FROM head.pro_payments
WHERE brigade_id = $1
ORDER BY paid_at DESC
`
)

// Querier - a pool or a transaction.
type Querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// ErrNotFound - no such open invoice.
var ErrNotFound = errors.New("no such open invoice")

// LoadKeys - the brigade's stored partner keys as the ledger needs them.
func LoadKeys(ctx context.Context, q Querier, brigadeID uuid.UUID) ([]KeyRow, error) {
	rows, err := q.Query(ctx, sqlLoadKeys, brigadeID)
	if err != nil {
		return nil, fmt.Errorf("keys: %w", err)
	}

	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (KeyRow, error) {
		var (
			k       KeyRow
			revoked pgtype.Timestamp
		)

		if err := r.Scan(&k.KeyID, &k.GoodID, &k.Kind, &k.IssuedAt, &revoked); err != nil {
			return k, err
		}

		if revoked.Valid {
			k.RevokedAt = revoked.Time
		}

		return k, nil
	})
}

// Issue stores the invoice with its lines unless one exists for the brigade
// and period end (then 0, false), and spends the credit ApplyCredits took
// (inv.CreditUses). status open queues the push with the vars the flow text
// uses: pro.invoice, or pro.invoice_credit when credit covered a part;
// status paid records the payment too (source and ref say which), and
// source credit means the invoice is covered by credit alone: the payment
// carries the credited amount and the push is pro.invoice_covered.
func Issue(ctx context.Context, q Querier, inv Invoice, issuedAt time.Time, status, source, ref string) (int64, bool, error) {
	var (
		paidAt pgtype.Timestamp
		id     int64
	)

	if status == StatusPaid {
		paidAt = pgtype.Timestamp{Time: issuedAt.UTC(), Valid: true}
	}

	switch err := q.QueryRow(ctx, sqlInsertInvoice, inv.BrigadeID, inv.Kind, inv.PeriodStart, inv.PeriodEnd, issuedAt.UTC(),
		inv.SubscriptionCents, inv.KeysCents, inv.TotalCents, status, paidAt, ref, "", inv.CreditCents).Scan(&id); {
	case errors.Is(err, pgx.ErrNoRows):
		return 0, false, nil
	case err != nil:
		return 0, false, fmt.Errorf("insert invoice: %w", err)
	}

	for _, l := range inv.Lines {
		var keyID *int64
		if l.KeyID != 0 {
			k := l.KeyID
			keyID = &k
		}

		if _, err := q.Exec(ctx, sqlInsertLine, id, l.Kind, l.Variant, keyID, l.GoodID, l.Days, l.PeriodDays, l.Cents,
			nullTime(l.StartedAt), nullTime(l.EndedAt)); err != nil {
			return id, true, fmt.Errorf("insert line: %w", err)
		}
	}

	for _, u := range inv.CreditUses {
		tag, err := q.Exec(ctx, sqlSpendCredit, u.CreditID, u.Cents)
		if err != nil {
			return id, true, fmt.Errorf("spend credit %d: %w", u.CreditID, err)
		}

		if tag.RowsAffected() != 1 {
			return id, true, fmt.Errorf("spend credit %d: balance below %d cents", u.CreditID, u.Cents)
		}

		if _, err := q.Exec(ctx, sqlInsertCreditUse, u.CreditID, id, u.Cents, issuedAt.UTC(), ""); err != nil {
			return id, true, fmt.Errorf("insert credit use: %w", err)
		}
	}

	switch status {
	case StatusOpen:
		event := EventInvoice
		if inv.CreditCents > 0 {
			event = EventInvoiceCredit
		}

		if _, err := q.Exec(ctx, sqlQueuePush, inv.BrigadeID, event, PushVars(id, inv)); err != nil {
			return id, true, fmt.Errorf("queue push: %w", err)
		}
	case StatusPaid:
		var amount *int64
		if source == SourceCredit {
			credited := inv.CreditCents
			amount = &credited
		}

		if _, err := q.Exec(ctx, sqlInsertPayment, inv.BrigadeID, id, amount, source, ref, issuedAt.UTC(), ""); err != nil {
			return id, true, fmt.Errorf("insert payment: %w", err)
		}

		if source == SourceCredit {
			if _, err := q.Exec(ctx, sqlQueuePush, inv.BrigadeID, EventInvoiceCovered, PushVars(id, inv)); err != nil {
				return id, true, fmt.Errorf("queue push: %w", err)
			}
		}
	}

	return id, true, nil
}

// PushVars - {{amount}} (what is due after credit), {{total}} (before it),
// {{credit}}, {{credit_left}}, {{total_cents}}, {{keys}}, {{period_from}},
// {{period_to}}, {{date}}, {{next_until}} (the period end a month on: the
// paid period after a covered invoice), {{invoice_id}} for the push text
// and buttons.
func PushVars(id int64, inv Invoice) map[string]string {
	// without credit the whole amount is due, whoever built the Invoice
	due := inv.DueCents
	if inv.CreditCents == 0 {
		due = inv.TotalCents
	}

	return map[string]string{
		"amount":      Amount(due),
		"total":       Amount(inv.TotalCents),
		"credit":      Amount(inv.CreditCents),
		"credit_left": Amount(inv.CreditLeftCents),
		"total_cents": strconv.FormatInt(inv.TotalCents, 10),
		"keys":        strconv.Itoa(inv.Keys),
		"period_from": inv.PeriodStart.UTC().Format("02.01.2006"),
		"period_to":   inv.PeriodEnd.UTC().Format("02.01.2006"),
		"date":        inv.PeriodEnd.UTC().Format("02.01.2006"),
		"next_until":  inv.PeriodEnd.UTC().AddDate(0, 1, 0).Format("02.01.2006"),
		"invoice_id":  strconv.FormatInt(id, 10),
	}
}

// MarkPaid settles the brigade's open invoices whose period ended by upTo
// and records one payment per invoice (amount unknown: the billing feed
// does not carry it). Returns the invoice ids.
func MarkPaid(ctx context.Context, q Querier, brigadeID uuid.UUID, upTo, paidAt time.Time, source, ref string) ([]int64, error) {
	rows, err := q.Query(ctx, sqlMarkPaid, brigadeID, upTo.UTC(), paidAt.UTC(), ref)
	if err != nil {
		return nil, fmt.Errorf("mark paid: %w", err)
	}

	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, fmt.Errorf("mark paid: %w", err)
	}

	for _, id := range ids {
		if _, err := q.Exec(ctx, sqlInsertPayment, brigadeID, id, nil, source, ref, paidAt.UTC(), ""); err != nil {
			return ids, fmt.Errorf("insert payment: %w", err)
		}
	}

	return ids, nil
}

// MarkPaidOne settles one open invoice by hand with an optional amount.
func MarkPaidOne(ctx context.Context, q Querier, invoiceID int64, amountCents *int64, paidAt time.Time, source, ref, note string) error {
	var brigadeID uuid.UUID

	switch err := q.QueryRow(ctx, sqlMarkPaidOne, invoiceID, paidAt.UTC(), ref).Scan(&brigadeID); {
	case errors.Is(err, pgx.ErrNoRows):
		return fmt.Errorf("invoice %d: %w", invoiceID, ErrNotFound)
	case err != nil:
		return fmt.Errorf("invoice %d: %w", invoiceID, err)
	}

	if _, err := q.Exec(ctx, sqlInsertPayment, brigadeID, invoiceID, amountCents, source, ref, paidAt.UTC(), note); err != nil {
		return fmt.Errorf("insert payment: %w", err)
	}

	return nil
}

// Void cancels an open invoice.
func Void(ctx context.Context, q Querier, invoiceID int64, note string) error {
	var brigadeID uuid.UUID

	switch err := q.QueryRow(ctx, sqlVoid, invoiceID, note).Scan(&brigadeID); {
	case errors.Is(err, pgx.ErrNoRows):
		return fmt.Errorf("invoice %d: %w", invoiceID, ErrNotFound)
	case err != nil:
		return fmt.Errorf("invoice %d: %w", invoiceID, err)
	}

	return nil
}

// Stored - an invoice row.
type Stored struct {
	InvoiceID         int64
	Kind              string
	PeriodStart       time.Time
	PeriodEnd         time.Time
	IssuedAt          time.Time
	SubscriptionCents int64
	KeysCents         int64
	TotalCents        int64
	Currency          string
	Status            string
	PaidAt            pgtype.Timestamp
	PaymentRef        string
	Note              string
	CreditCents       int64
}

// Pool and Tx satisfy Querier.
var (
	_ Querier = (*pgxpool.Pool)(nil)
	_ Querier = pgx.Tx(nil)
)

// Payment - a payment row.
type Payment struct {
	PaymentID   int64
	InvoiceID   int64
	AmountCents pgtype.Int8
	Currency    string
	Source      string
	Ref         string
	PaidAt      time.Time
	Note        string
}

// List - the brigade's invoices, newest period first.
func List(ctx context.Context, db *pgxpool.Pool, brigadeID uuid.UUID) ([]Stored, error) {
	rows, err := db.Query(ctx, sqlListInvoices, brigadeID)
	if err != nil {
		return nil, fmt.Errorf("invoices: %w", err)
	}

	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Stored, error) {
		var s Stored

		err := r.Scan(&s.InvoiceID, &s.Kind, &s.PeriodStart, &s.PeriodEnd, &s.IssuedAt, &s.SubscriptionCents, &s.KeysCents, &s.TotalCents,
			&s.Currency, &s.Status, &s.PaidAt, &s.PaymentRef, &s.Note, &s.CreditCents)

		return s, err
	})
}

// Lines - the lines of an invoice.
func Lines(ctx context.Context, db *pgxpool.Pool, invoiceID int64) ([]Line, error) {
	rows, err := db.Query(ctx, sqlListLines, invoiceID)
	if err != nil {
		return nil, fmt.Errorf("lines: %w", err)
	}

	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Line, error) {
		var (
			l              Line
			started, ended pgtype.Timestamp
		)

		if err := r.Scan(&l.Kind, &l.Variant, &l.KeyID, &l.GoodID, &l.Days, &l.PeriodDays, &l.Cents, &started, &ended); err != nil {
			return l, err
		}

		if started.Valid {
			l.StartedAt = started.Time
		}

		if ended.Valid {
			l.EndedAt = ended.Time
		}

		return l, nil
	})
}

// Payments - the brigade's payments, newest first.
func Payments(ctx context.Context, db *pgxpool.Pool, brigadeID uuid.UUID) ([]Payment, error) {
	rows, err := db.Query(ctx, sqlListPayments, brigadeID)
	if err != nil {
		return nil, fmt.Errorf("payments: %w", err)
	}

	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Payment, error) {
		var p Payment

		err := r.Scan(&p.PaymentID, &p.InvoiceID, &p.AmountCents, &p.Currency, &p.Source, &p.Ref, &p.PaidAt, &p.Note)

		return p, err
	})
}

func nullTime(t time.Time) pgtype.Timestamp {
	if t.IsZero() {
		return pgtype.Timestamp{}
	}

	return pgtype.Timestamp{Time: t.UTC(), Valid: true}
}
