package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/vpngen/ministry/internal/core"
	"github.com/vpngen/ministry/internal/procards"
	"github.com/vpngen/ministry/internal/proledger"
)

var errNotProvisioned = errors.New("brigade is not provisioned")

const (
	sqlLockPro = `
SELECT state, trial_until, paid_until, trial_used_at
FROM head.brigadier_pro
WHERE brigade_id = $1
FOR UPDATE
`
	sqlVIPActive = `
SELECT COALESCE(vip_expire > $2, false)
FROM head.brigadier_vip
WHERE brigade_id = $1
`
	sqlOtherTrial = `
SELECT until
FROM head.pro_trial_claims
WHERE telegram_id = $1 AND brigade_id <> $2 AND ended_at IS NULL AND until > $3
ORDER BY until DESC
LIMIT 1
`
	sqlUpsertPro = `
INSERT INTO head.brigadier_pro (brigade_id, state, trial_until, paid_until, trial_used_at, finalizer, reason)
VALUES ($1, $2, $3, $4, $5, false, '')
ON CONFLICT (brigade_id) DO UPDATE SET
	state = EXCLUDED.state,
	trial_until = EXCLUDED.trial_until,
	paid_until = EXCLUDED.paid_until,
	trial_used_at = COALESCE(head.brigadier_pro.trial_used_at, EXCLUDED.trial_used_at),
	finalizer = false,
	reason = ''
`
	sqlAddAction = `
INSERT INTO head.brigadier_pro_actions (brigade_id, event_time, event_name, event_info)
VALUES ($1, $2, $3, $4)
`
	sqlAddClaim = `
INSERT INTO head.pro_trial_claims (telegram_id, brigade_id, claimed_at, until)
VALUES ($1, $2, $3, $4)
`
	// PRO brigadiers keep their own chat table (Yusup, 2026-12-10): readpush
	// delivers pro.* through it, and the free lifecycle never sees them here.
	sqlUpsertProTelegramID = `
INSERT INTO head.pro_telegram_ids (brigade_id, telegram_id, lang)
VALUES ($1, $2, $3)
ON CONFLICT (brigade_id) DO UPDATE SET telegram_id = EXCLUDED.telegram_id, lang = EXCLUDED.lang,
	update_time = NOW() AT TIME ZONE 'UTC'
`
	// Day-0 push of Nataliia's trial series: the PRO guide, delivered by the
	// bot right after the claim (readpush, stage push_pro_guide in the PRO flow).
	// The welcome of day 0 is the bot's own answer to the claim. The rest of the
	// series is queued by ckpro.
	sqlQueueGuidePush = `
INSERT INTO head.push_messages (brigade_id, event_type)
VALUES ($1, $2)
ON CONFLICT (brigade_id, event_type) DO NOTHING
`
)

// eventGuide is the day-0 guide push (the same name is listed in cmd/ckpro).
const eventGuide = "pro.guide"

// claim decides and, when granted, records the PRO period in one transaction.
// The node is switched later by ckpro (finalizer = false). The Telegram id is
// linked in pro_telegram_ids so the pro.* pushes reach this chat. A VIP
// brigade also gets its «VIP bank» (proledger credit, row 47): the prepaid
// VIP days left at the switch at vipCreditCents per 30 days (0 = no credit).
func claim(ctx context.Context, db *pgxpool.Pool, brigadeID uuid.UUID, tgid int64, lang string,
	now time.Time, trialDays int, vipCreditCents int64,
) (decision, error) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return decision{}, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)

	// The brigade must live on a realm: the trial is switched on its node.
	if _, _, _, err := core.FetchBrigadeRealm(ctx, tx, brigadeID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return decision{}, errNotProvisioned
		}

		return decision{}, fmt.Errorf("fetch realm: %w", err)
	}

	rec, err := lockPro(ctx, tx, brigadeID)
	if err != nil {
		return decision{}, err
	}

	var vipActive bool
	if err := tx.QueryRow(ctx, sqlVIPActive, brigadeID, now).Scan(&vipActive); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return decision{}, fmt.Errorf("vip: %w", err)
	}

	var otherTrial pgtype.Timestamp
	if err := tx.QueryRow(ctx, sqlOtherTrial, tgid, brigadeID, now).Scan(&otherTrial); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return decision{}, fmt.Errorf("other trial: %w", err)
	}

	d := decide(now, rec, vipActive, tsTime(otherTrial), trialDays)
	if !d.granted() {
		return d, nil
	}

	var trialUntil, paidUntil pgtype.Timestamp
	switch d.State {
	case stateTrial:
		trialUntil = pgtype.Timestamp{Time: d.Until, Valid: true}
	case statePaid:
		paidUntil = pgtype.Timestamp{Time: d.Until, Valid: true}
	}

	// The VIP upgrade is paid from day one, not a free period: trial_used_at
	// stays as it is (Yusup, 2026-12-17).
	trialUsedAt := pgtype.Timestamp{Time: now, Valid: !d.VIP}

	if _, err := tx.Exec(ctx, sqlUpsertPro, brigadeID, d.State, trialUntil, paidUntil, trialUsedAt); err != nil {
		return decision{}, fmt.Errorf("upsert pro: %w", err)
	}

	info := fmt.Sprintf("protrial tgid=%d until=%s", tgid, d.Until.UTC().Format(time.RFC3339))
	if d.VIP {
		info += " vip-upgrade paid-from-day-one first-invoice-in-a-month"
	}

	if _, err := tx.Exec(ctx, sqlAddAction, brigadeID, now, d.State, info); err != nil {
		return decision{}, fmt.Errorf("add action: %w", err)
	}

	if d.State == stateTrial {
		if _, err := tx.Exec(ctx, sqlAddClaim, tgid, brigadeID, now, d.Until); err != nil {
			return decision{}, fmt.Errorf("add claim: %w", err)
		}
	}

	if _, err := tx.Exec(ctx, sqlUpsertProTelegramID, brigadeID, tgid, lang); err != nil {
		return decision{}, fmt.Errorf("upsert pro telegram id: %w", err)
	}

	if _, err := tx.Exec(ctx, sqlQueueGuidePush, brigadeID, eventGuide); err != nil {
		return decision{}, fmt.Errorf("queue guide push: %w", err)
	}

	// Paid from day one means the card to pay with goes out now (CARDS.md,
	// decision of 2026-11-17: card after the PRO payment, never in a trial),
	// and the prepaid VIP time becomes credit for the invoices after the free
	// month (Yusup, 2026-12-25: «each month counts as 10 EUR»).
	if d.VIP {
		giveCard(ctx, tx, brigadeID, tgid, now)

		if err := grantVIPCredit(ctx, tx, brigadeID, now, vipCreditCents); err != nil {
			return decision{}, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return decision{}, fmt.Errorf("commit: %w", err)
	}

	return d, nil
}

// giveCard hands the Generator Card out inside the claim transaction, in a
// savepoint so that no card problem can undo the PRO switch: an empty pool is
// left to ckpro (it retries every minute once proctl card -import refilled
// it), a chat that already has a card is journaled and final, anything else
// is logged and also left to ckpro.
func giveCard(ctx context.Context, tx pgx.Tx, brigadeID uuid.UUID, tgid int64, now time.Time) {
	sp, err := tx.Begin(ctx)
	if err != nil {
		log.Printf("%s: brigade %s: card savepoint: %s\n", LogTag, brigadeID, err)

		return
	}

	card, err := procards.Give(ctx, sp, brigadeID, tgid, now, "protrial vip upgrade")

	switch {
	case err == nil:
		log.Printf("%s: brigade %s: card %d queued (push %s)\n", LogTag, brigadeID, card.CardID, procards.EventCard)
	case errors.Is(err, procards.ErrChatHasCard):
		log.Printf("%s: brigade %s: no card, chat already got card %d\n", LogTag, brigadeID, card.CardID)
	case errors.Is(err, procards.ErrPoolEmpty), errors.Is(err, procards.ErrHasCard):
		log.Printf("%s: brigade %s: card not given now: %s\n", LogTag, brigadeID, err)
	default:
		log.Printf("%s: brigade %s: card failed, left to ckpro: %s\n", LogTag, brigadeID, err)
		sp.Rollback(ctx)

		return
	}

	if err := sp.Commit(ctx); err != nil {
		log.Printf("%s: brigade %s: card savepoint commit: %s\n", LogTag, brigadeID, err)
	}
}

// eventCredit is the journal event of the VIP bank grant.
const eventCredit = "credit"

// grantVIPCredit writes the credit of the prepaid VIP days left (nothing
// when the VIP has no date, is over, or perMonth is 0) with a journal row.
func grantVIPCredit(ctx context.Context, tx pgx.Tx, brigadeID uuid.UUID, now time.Time, perMonth int64) error {
	if perMonth <= 0 {
		return nil
	}

	vipUntil, err := proledger.VIPPrepaidUntil(ctx, tx, brigadeID)
	if err != nil {
		return err
	}

	cents := proledger.VIPCreditCents(now, vipUntil, perMonth)
	if cents <= 0 {
		log.Printf("%s: brigade %s: no VIP credit (vip until %s)\n", LogTag, brigadeID, vipUntil.Format(time.RFC3339))

		return nil
	}

	note := fmt.Sprintf("vip prepaid to %s: %d day(s) at %d cents per 30 days", vipUntil.Format("2006-01-02"), proledger.VIPCreditDays(now, vipUntil), perMonth)

	id, err := proledger.Grant(ctx, tx, brigadeID, proledger.CreditSourceVIP, cents, now, note)
	if err != nil {
		return fmt.Errorf("vip credit: %w", err)
	}

	if _, err := tx.Exec(ctx, sqlAddAction, brigadeID, now, eventCredit, fmt.Sprintf("credit %d: %s (%s)", id, proledger.Amount(cents), note)); err != nil {
		return fmt.Errorf("add action: %w", err)
	}

	log.Printf("%s: brigade %s: VIP credit %d of %s (%s)\n", LogTag, brigadeID, id, proledger.Amount(cents), note)

	return nil
}

func lockPro(ctx context.Context, tx pgx.Tx, brigadeID uuid.UUID) (proRecord, error) {
	var (
		state                              string
		trialUntil, paidUntil, trialUsedAt pgtype.Timestamp
	)

	err := tx.QueryRow(ctx, sqlLockPro, brigadeID).Scan(&state, &trialUntil, &paidUntil, &trialUsedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return proRecord{}, nil
	}

	if err != nil {
		return proRecord{}, fmt.Errorf("lock pro: %w", err)
	}

	return proRecord{Exists: true, State: state, TrialUntil: tsTime(trialUntil),
		PaidUntil: tsTime(paidUntil), TrialUsedAt: tsTime(trialUsedAt)}, nil
}

func tsTime(ts pgtype.Timestamp) time.Time {
	if !ts.Valid {
		return time.Time{}
	}

	return ts.Time.UTC()
}
