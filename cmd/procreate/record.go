package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// One new PRO brigade per Telegram id, for good: any trial claim of the
	// chat, ended or not, on whatever brigade, closes this path.
	sqlTrialUsed = `
SELECT 1
FROM head.pro_trial_claims
WHERE telegram_id = $1
LIMIT 1
`
	// A chat that owns a live brigade (free, VIP or PRO) is sent to «I have
	// a brigade»: PRO is added to it, no second brigade is made. Live means
	// built on a realm (head.brigadiers): a VIP reservation (reqvipid) links
	// the chat in vip_telegram_ids to a brigade id that was never built, and
	// 5121 of 6269 chats carry such a link (2026-12-25), so without the join
	// a person with no brigade at all was told he has one.
	sqlHasBrigade = `
SELECT t.brigade_id
FROM (
	SELECT brigade_id, telegram_id FROM head.free_telegram_ids
	UNION ALL
	SELECT brigade_id, telegram_id FROM head.vip_telegram_ids
	UNION ALL
	SELECT brigade_id, telegram_id FROM head.pro_telegram_ids
) t
JOIN head.brigadiers b ON b.brigade_id = t.brigade_id
LEFT JOIN head.deleted_brigadiers d ON d.brigade_id = t.brigade_id
WHERE t.telegram_id = $1 AND d.brigade_id IS NULL
LIMIT 1
`
	// The same five writes protrial makes for a granted trial
	// (cmd/protrial/claim.go), minus the lock: the brigade is seconds old and
	// nobody else knows it yet. finalizer false: ckpro relays proon on its
	// next run; the node already starts in trial (addbrigade -pro-state), so
	// the relay is a no-op there and the realm learns the PRO mark from it.
	sqlUpsertPro = `
INSERT INTO head.brigadier_pro (brigade_id, state, trial_until, paid_until, trial_used_at, finalizer, reason)
VALUES ($1, 'trial', $2, NULL, $3, false, '')
ON CONFLICT (brigade_id) DO UPDATE SET
	state = 'trial',
	trial_until = EXCLUDED.trial_until,
	paid_until = NULL,
	trial_used_at = COALESCE(head.brigadier_pro.trial_used_at, EXCLUDED.trial_used_at),
	finalizer = false,
	reason = ''
`
	sqlAddAction = `
INSERT INTO head.brigadier_pro_actions (brigade_id, event_time, event_name, event_info)
VALUES ($1, $2, 'trial', $3)
`
	sqlAddClaim = `
INSERT INTO head.pro_trial_claims (telegram_id, brigade_id, claimed_at, until)
VALUES ($1, $2, $3, $4)
`
	sqlUpsertProTelegramID = `
INSERT INTO head.pro_telegram_ids (brigade_id, telegram_id, lang)
VALUES ($1, $2, $3)
ON CONFLICT (brigade_id) DO UPDATE SET telegram_id = EXCLUDED.telegram_id, lang = EXCLUDED.lang,
	update_time = NOW() AT TIME ZONE 'UTC'
`
	// The brigade is also an ordinary brigade of this chat: when the trial
	// ends unpaid it goes on as a free one, with the free lifecycle and its
	// pushes (ckfree skips it while PRO is active).
	sqlUpsertFreeTelegramID = `
INSERT INTO head.free_telegram_ids (brigade_id, telegram_id, lang)
VALUES ($1, $2, $3)
ON CONFLICT (brigade_id) DO UPDATE SET telegram_id = EXCLUDED.telegram_id, lang = EXCLUDED.lang
`
	sqlQueueGuidePush = `
INSERT INTO head.push_messages (brigade_id, event_type)
VALUES ($1, $2)
ON CONFLICT (brigade_id, event_type) DO NOTHING
`
)

// eventGuide is the day-0 guide push (the same name is listed in cmd/ckpro).
const eventGuide = "pro.guide"

func trialUsed(ctx context.Context, db *pgxpool.Pool, tgid int64) (bool, error) {
	var one int

	switch err := db.QueryRow(ctx, sqlTrialUsed, tgid).Scan(&one); {
	case errors.Is(err, pgx.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("trial claims: %w", err)
	}

	return true, nil
}

func hasBrigade(ctx context.Context, db *pgxpool.Pool, tgid int64) (uuid.UUID, bool, error) {
	var id uuid.UUID

	switch err := db.QueryRow(ctx, sqlHasBrigade, tgid).Scan(&id); {
	case errors.Is(err, pgx.ErrNoRows):
		return uuid.Nil, false, nil
	case err != nil:
		return uuid.Nil, false, fmt.Errorf("telegram ids: %w", err)
	}

	return id, true, nil
}

// recordTrial writes the PRO trial of the brigade just created, in one
// transaction. No Generator Card here: cards go out after a PRO payment,
// never in a trial (decision 2026-11-17, as protrial does).
func recordTrial(ctx context.Context, db *pgxpool.Pool, brigadeID uuid.UUID, tgid int64, lang string, now, until time.Time) error {
	tx, err := db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}

	defer tx.Rollback(ctx)

	ts := func(t time.Time) pgtype.Timestamp { return pgtype.Timestamp{Time: t, Valid: true} }

	if _, err := tx.Exec(ctx, sqlUpsertPro, brigadeID, ts(until), ts(now)); err != nil {
		return fmt.Errorf("upsert pro: %w", err)
	}

	info := fmt.Sprintf("procreate tgid=%d until=%s new-brigade", tgid, until.UTC().Format(time.RFC3339))

	if _, err := tx.Exec(ctx, sqlAddAction, brigadeID, now, info); err != nil {
		return fmt.Errorf("add action: %w", err)
	}

	if _, err := tx.Exec(ctx, sqlAddClaim, tgid, brigadeID, now, until); err != nil {
		return fmt.Errorf("add claim: %w", err)
	}

	if _, err := tx.Exec(ctx, sqlUpsertProTelegramID, brigadeID, tgid, lang); err != nil {
		return fmt.Errorf("upsert pro telegram id: %w", err)
	}

	if _, err := tx.Exec(ctx, sqlUpsertFreeTelegramID, brigadeID, tgid, lang); err != nil {
		return fmt.Errorf("upsert free telegram id: %w", err)
	}

	if _, err := tx.Exec(ctx, sqlQueueGuidePush, brigadeID, eventGuide); err != nil {
		return fmt.Errorf("queue guide push: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}

	return nil
}
