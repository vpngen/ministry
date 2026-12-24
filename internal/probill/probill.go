// Package probill turns paid PRO subscription goods of the partner's feed
// into PRO state (PRO_STATE_TRIAL.md 8.2 item 3, decision 25): the brigadier
// pays a PRO subscription product through the partner's checkout, the good
// lands on the billing user of their Telegram id (reserved by the bot before
// the pay buttons), the feed lists it, ckpro makes the brigade paid until the
// good's expiry. A renewal only moves paid_until; a cancelled subscription
// stops moving it and the usual grace -> expired path ends the PRO.
package probill

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/vpngen/ministry/internal/partner"
	"github.com/vpngen/ministry/internal/proledger"
	"github.com/vpngen/ministry/internal/prostate"
)

// EventPaidStarted is the push queued when a brigade becomes paid (the bot
// renders the PRO flow stage push_pro_paid_started).
const EventPaidStarted = "pro.paid_started"

const (
	sqlBrigadeExists = `
SELECT EXISTS (
  SELECT 1 FROM head.brigadiers_ids b
  LEFT JOIN head.deleted_brigadiers d ON d.brigade_id = b.brigade_id
  WHERE b.brigade_id = $1 AND d.brigade_id IS NULL)
`
	sqlProRow = `
SELECT state, paid_until FROM head.brigadier_pro WHERE brigade_id = $1
`
	// Another brigade of the same person (same covered Telegram id) that has a
	// PRO row: the one-billing-user-per-Telegram-id case, where a payment lands
	// on an older billing user than the brigade the person claimed PRO for.
	// The brigade recorded as living on this billing user (newest binding).
	sqlBoundBrigade = `
SELECT brigade_id FROM head.brigadier_billing_users WHERE user_id = $1 ORDER BY bound_at DESC LIMIT 1
`
	sqlSameChatBrigade = `
SELECT p.brigade_id
FROM head.pro_telegram_ids p
JOIN head.brigadier_pro bp ON bp.brigade_id = p.brigade_id
LEFT JOIN head.deleted_brigadiers d ON d.brigade_id = p.brigade_id
WHERE d.brigade_id IS NULL AND p.brigade_id <> $1
  AND p.telegram_id IN (SELECT telegram_id FROM head.pro_telegram_ids WHERE brigade_id = $1
                        UNION SELECT telegram_id FROM head.vip_telegram_ids WHERE brigade_id = $1)
ORDER BY p.update_time DESC
LIMIT 1
`
	// A brigade that becomes PRO straight from a payment (no claim through the
	// bot) gets its chat from the VIP table, so the pro.* pushes have somewhere to go.
	sqlCopyChat = `
INSERT INTO head.pro_telegram_ids (brigade_id, telegram_id)
SELECT brigade_id, telegram_id FROM head.vip_telegram_ids WHERE brigade_id = $1
ON CONFLICT DO NOTHING
`
	sqlTrialUsed = `
SELECT trial_used_at FROM head.brigadier_pro WHERE brigade_id = $1
`
	// vars: {{until}} for the flow text (push_messages.vars, patch 028)
	sqlQueuePush = `
INSERT INTO head.push_messages (brigade_id, event_type, vars)
VALUES ($1, $2, $3)
ON CONFLICT (brigade_id, event_type) DO NOTHING
`
)

// Claim is one user's paid PRO subscription as the feed shows it.
type Claim struct {
	User    uuid.UUID // the partner's user id = obfuscated brigade id
	Brigade uuid.UUID // cfg.UserID(User)
	Until   time.Time // the latest expiry among the subscription goods
	Goods   []string  // what paid: "good <id> product <pid> (<provider>) until <t>"
}

// Collect keeps the active subscription goods of the feed and folds them
// into one claim per user, sorted by brigade id.
func Collect(feed []partner.Good, cfg partner.Config, now time.Time) []Claim {
	byUser := map[uuid.UUID]*Claim{}

	for _, g := range feed {
		if !cfg.IsSubscription(g.ProductID) || !g.Expiry.After(now) {
			continue
		}

		c, ok := byUser[g.UserID]
		if !ok {
			c = &Claim{User: g.UserID, Brigade: cfg.UserID(g.UserID)}
			byUser[g.UserID] = c
		}

		if g.Expiry.After(c.Until) {
			c.Until = g.Expiry.UTC()
		}

		c.Goods = append(c.Goods, fmt.Sprintf("good %s product %s (%s) until %s", g.GoodID, g.ProductID, g.Provider, g.Expiry.UTC().Format(time.RFC3339)))
	}

	out := make([]Claim, 0, len(byUser))
	for _, c := range byUser {
		sort.Strings(c.Goods)
		out = append(out, *c)
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Brigade.String() < out[j].Brigade.String() })

	return out
}

// Result of one Apply.
type Result struct {
	Started      int // brigades that became paid (first payment, or paid again after expired / cancelled)
	Extended     int // paid_until moved (renewal)
	Created      int // PRO rows made for brigades that never claimed PRO (bought outright)
	Reattributed int // applied to another brigade of the same Telegram id
	Bound        int // applied to the brigade bound to the billing user (billinguser)
	Unchanged    int // already paid at least as long
	Orphans      int // goods on users we cannot map to a brigade
	Notes        []string
}

// Changed: anything written. Reattributed and Bound say how a claim was
// routed, not that it changed anything (a renewal seen again is unchanged).
func (r Result) Changed() int { return r.Started + r.Extended + r.Created }

// Apply writes the claims: one transaction per claim, a database error stops
// the run (the next one retries), an unmappable claim is noted and skipped.
func Apply(ctx context.Context, db *pgxpool.Pool, claims []Claim, now time.Time) (*Result, error) {
	return ApplyWithPrices(ctx, db, claims, now, nil)
}

// ApplyWithPrices is Apply that also keeps the ledger (internal/proledger)
// when prices is set: a first payment writes the invoice of the first paid
// month as paid, a renewal writes the invoice of the month that ended as
// paid and settles any open invoice up to the new paid_until, and every
// payment leaves a row in pro_payments (amount unknown: the feed has none).
func ApplyWithPrices(ctx context.Context, db *pgxpool.Pool, claims []Claim, now time.Time, prices *proledger.Prices) (*Result, error) {
	res := &Result{}

	for _, c := range claims {
		if err := applyOne(ctx, db, c, res, now, prices); err != nil {
			return res, err
		}
	}

	return res, nil
}

func applyOne(ctx context.Context, db *pgxpool.Pool, c Claim, res *Result, now time.Time, prices *proledger.Prices) error {
	tx, err := db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)

	target := c.Brigade
	how := "paid by billing"

	// A brigade bound to this billing user (billinguser, patch 031) comes
	// first: the person's one user at the partner carries the goods of the
	// brigade that lives on it, not of the brigade its id decodes to.
	var bound uuid.UUID
	switch err := tx.QueryRow(ctx, sqlBoundBrigade, c.User).Scan(&bound); {
	case err == nil:
		how = fmt.Sprintf("paid by billing via bound billing user %s", c.User)
		target = bound
		res.Bound++
	case errors.Is(err, pgx.ErrNoRows):
	default:
		return fmt.Errorf("bound brigade of %s: %w", c.User, err)
	}

	var (
		state     string
		paidUntil pgtype.Timestamp
	)

	switch err := tx.QueryRow(ctx, sqlProRow, target).Scan(&state, &paidUntil); {
	case errors.Is(err, pgx.ErrNoRows):
		// no PRO row for this brigade: the same person's claimed brigade, or a brigade buying PRO outright
		var other uuid.UUID

		switch err := tx.QueryRow(ctx, sqlSameChatBrigade, target).Scan(&other); {
		case err == nil:
			how = fmt.Sprintf("paid by billing via older billing user %s (brigade %s) of the same Telegram id", c.User, target)
			target = other

			if err := tx.QueryRow(ctx, sqlProRow, target).Scan(&state, &paidUntil); err != nil {
				return fmt.Errorf("pro row of %s: %w", target, err)
			}

			res.Reattributed++
		case errors.Is(err, pgx.ErrNoRows):
			var exists bool
			if err := tx.QueryRow(ctx, sqlBrigadeExists, target).Scan(&exists); err != nil {
				return fmt.Errorf("brigade %s: %w", target, err)
			}

			if !exists {
				res.Orphans++
				res.Notes = append(res.Notes, fmt.Sprintf("orphan: user %s is no brigade of ours; %s", c.User, joinGoods(c.Goods)))

				return nil
			}

			if _, err := tx.Exec(ctx, sqlCopyChat, target); err != nil {
				return fmt.Errorf("copy chat of %s: %w", target, err)
			}

			how = "paid by billing, PRO bought outright (no claim)"
			res.Created++
		default:
			return fmt.Errorf("same chat lookup for %s: %w", target, err)
		}
	case err != nil:
		return fmt.Errorf("pro row of %s: %w", target, err)
	}

	if state == "paid" && paidUntil.Valid && !c.Until.After(paidUntil.Time) {
		res.Unchanged++

		return nil
	}

	until := pgtype.Timestamp{Time: c.Until, Valid: true}

	prev, err := prostate.SetPaid(ctx, tx, target, until, "billing feed", how+": "+joinGoods(c.Goods))
	if err != nil {
		return fmt.Errorf("brigade %s: %w", target, err)
	}

	switch {
	case prev.State == "paid":
		res.Extended++
		res.Notes = append(res.Notes, fmt.Sprintf("renewed: brigade %s paid until %s", target, c.Until.Format(time.RFC3339)))
	default:
		res.Started++
		res.Notes = append(res.Notes, fmt.Sprintf("paid: brigade %s (was %q) until %s", target, prev.State, c.Until.Format(time.RFC3339)))

		vars := map[string]string{"until": c.Until.Format("02.01.2006")}
		if _, err := tx.Exec(ctx, sqlQueuePush, target, EventPaidStarted, vars); err != nil {
			return fmt.Errorf("queue push for %s: %w", target, err)
		}
	}

	if prices != nil {
		if err := keepLedger(ctx, tx, target, prev, c, now, *prices, res); err != nil {
			return fmt.Errorf("ledger for %s: %w", target, err)
		}
	}

	return tx.Commit(ctx)
}

// keepLedger writes what the payment means for the books, inside the
// payment's transaction:
//   - a renewal (was paid until P, now until c.Until): the invoice of the
//     month that ended at P, status paid, unless ckpro issued it already as
//     open, in which case MarkPaid settles it; any other open invoice up to
//     the new paid_until is settled too;
//   - a first payment (was trial, expired, cancelled or nothing): the invoice
//     of the first paid month [now, c.Until), kind start, status paid: 10 EUR
//     when the brigade had its free period (trial_used_at set), the full
//     price otherwise.
func keepLedger(ctx context.Context, tx pgx.Tx, brigadeID uuid.UUID, prev prostate.Previous, c Claim, now time.Time, prices proledger.Prices, res *Result) error {
	ref := "billing feed: " + joinGoods(c.Goods)

	if prev.State == "paid" && prev.PaidUntil.Valid {
		ended := prev.PaidUntil.Time.UTC()

		keys, err := proledger.LoadKeys(ctx, tx, brigadeID)
		if err != nil {
			return err
		}

		inv := proledger.Compute(brigadeID, proledger.KindPeriod, ended.AddDate(0, -1, 0), ended,
			prices.SubscriptionCents, proledger.VariantMonth, keys, prices, false)

		id, created, err := proledger.Issue(ctx, tx, inv, now, proledger.StatusPaid, proledger.SourceBilling, ref)
		if err != nil {
			return err
		}

		if created {
			res.Notes = append(res.Notes, fmt.Sprintf("ledger: invoice %d of the month to %s written as paid (%s)", id, ended.Format("2006-01-02"), proledger.Amount(inv.TotalCents)))
		}

		settled, err := proledger.MarkPaid(ctx, tx, brigadeID, c.Until, now, proledger.SourceBilling, ref)
		if err != nil {
			return err
		}

		for _, id := range settled {
			res.Notes = append(res.Notes, fmt.Sprintf("ledger: open invoice %d settled by the renewal", id))
		}

		return nil
	}

	var trialUsed pgtype.Timestamp
	if err := tx.QueryRow(ctx, sqlTrialUsed, brigadeID).Scan(&trialUsed); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("trial used: %w", err)
	}

	cents, variant := prices.SubscriptionCents, proledger.VariantMonth
	if trialUsed.Valid {
		cents, variant = prices.FirstMonthCents, proledger.VariantFirstMonth
	}

	inv := proledger.Compute(brigadeID, proledger.KindStart, now, c.Until, cents, variant, nil, prices, false)

	id, created, err := proledger.Issue(ctx, tx, inv, now, proledger.StatusPaid, proledger.SourceBilling, ref)
	if err != nil {
		return err
	}

	if created {
		res.Notes = append(res.Notes, fmt.Sprintf("ledger: first paid month invoice %d written as paid (%s)", id, proledger.Amount(inv.TotalCents)))
	}

	return nil
}

func joinGoods(goods []string) string {
	out := ""

	for i, g := range goods {
		if i > 0 {
			out += "; "
		}

		out += g
	}

	return out
}
