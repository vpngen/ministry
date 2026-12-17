package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Push events. Texts come from the PRO flow in the admin panel (bot
// push_sync.go, stage id push_<event with dots as underscores>). The trial
// series follows Nataliia's "тексты пушей на 14 дней триала" (2026-12-09): the
// day-0 welcome is the bot's own answer to the claim, the day-0 guide is queued
// by protrial, the tips of days 1, 3, 5, 7 and 10 count from the trial start,
// the countdown (2 and 1 days left) from the trial end, the ending on expiry.
// Counting the countdown from the end keeps it right when PRO_TRIAL_DAYS changes.
const (
	EventGuide      = "pro.guide" // queued by protrial, listed for the record
	EventTrialDay1  = "pro.trial_day1"
	EventTrialDay3  = "pro.trial_day3"
	EventTrialDay5  = "pro.trial_day5"
	EventTrialDay7  = "pro.trial_day7"
	EventTrialDay10 = "pro.trial_day10"
	EventTrial2d    = "pro.trial_2d"
	EventTrial1d    = "pro.trial_1d"
	EventTrialEnded = "pro.trial_ended"
	EventPaid3d     = "pro.paid_3d"
	EventExpired    = "pro.expired"
)

const (
	sqlExpireTrials = `
UPDATE head.brigadier_pro
SET state = 'expired', finalizer = false, reason = 'trial ended'
WHERE state = 'trial' AND trial_until IS NOT NULL AND trial_until < $1
RETURNING brigade_id
`
	sqlExpirePaid = `
UPDATE head.brigadier_pro
SET state = 'expired', finalizer = false, reason = 'payment overdue'
WHERE state = 'paid' AND paid_until IS NOT NULL AND paid_until + $2 * INTERVAL '1 DAY' < $1
RETURNING brigade_id
`
	sqlEndClaims = `
UPDATE head.pro_trial_claims
SET ended_at = $2
WHERE brigade_id = $1 AND ended_at IS NULL
`
	sqlAddAction = `
INSERT INTO head.brigadier_pro_actions (brigade_id, event_time, event_name, event_info)
VALUES ($1, NOW() AT TIME ZONE 'UTC', $2, $3)
`
	sqlQueuePush = `
INSERT INTO head.push_messages (brigade_id, event_type)
VALUES ($1, $2)
ON CONFLICT (brigade_id, event_type) DO NOTHING
`
	// Reminders: once per brigade and event, only while the period is still running.
	sqlQueueTrialReminder = `
INSERT INTO head.push_messages (brigade_id, event_type)
SELECT bp.brigade_id, $1
FROM head.brigadier_pro bp
LEFT JOIN head.deleted_brigadiers d ON d.brigade_id = bp.brigade_id
WHERE d.brigade_id IS NULL
  AND bp.state = 'trial'
  AND bp.trial_until IS NOT NULL
  AND bp.trial_until > $2
  AND bp.trial_until <= $2 + $3 * INTERVAL '1 DAY'
ON CONFLICT (brigade_id, event_type) DO NOTHING
`
	// Tips: once per brigade and event, N days after the trial start
	// (trial_used_at is written at the claim), while the trial still runs. A
	// tip more than a day late is skipped, so a stalled timer does not burst
	// the whole series at once.
	sqlQueueTrialTip = `
INSERT INTO head.push_messages (brigade_id, event_type)
SELECT bp.brigade_id, $1
FROM head.brigadier_pro bp
LEFT JOIN head.deleted_brigadiers d ON d.brigade_id = bp.brigade_id
WHERE d.brigade_id IS NULL
  AND bp.state = 'trial'
  AND bp.trial_until IS NOT NULL
  AND bp.trial_until > $2
  AND bp.trial_used_at IS NOT NULL
  AND bp.trial_used_at + $3::int * INTERVAL '1 DAY' <= $2
  AND bp.trial_used_at + ($3::int + 1) * INTERVAL '1 DAY' > $2
ON CONFLICT (brigade_id, event_type) DO NOTHING
`
	sqlQueuePaidReminder = `
INSERT INTO head.push_messages (brigade_id, event_type)
SELECT bp.brigade_id, $1
FROM head.brigadier_pro bp
LEFT JOIN head.deleted_brigadiers d ON d.brigade_id = bp.brigade_id
WHERE d.brigade_id IS NULL
  AND bp.state = 'paid'
  AND bp.paid_until IS NOT NULL
  AND bp.paid_until > $2
  AND bp.paid_until <= $2 + $3 * INTERVAL '1 DAY'
ON CONFLICT (brigade_id, event_type) DO NOTHING
`
)

// expireTrials closes trials whose end passed: state expired (node switch by
// applyToNodes), the Telegram claim ended, one pro.trial_ended push.
func expireTrials(ctx context.Context, db *pgxpool.Pool, now time.Time, silent bool) error {
	ids, err := updateReturningIDs(ctx, db, sqlExpireTrials, now)
	if err != nil {
		return fmt.Errorf("expire trials: %w", err)
	}

	for _, id := range ids {
		if err := endPeriod(ctx, db, id, now, "trial ended", EventTrialEnded); err != nil {
			return err
		}

		if !silent {
			fmt.Fprintf(os.Stderr, "%s: trial ended: %s\n", LogTag, id)
		}
	}

	return nil
}

// expirePaid closes paid periods older than paid_until + grace days.
func expirePaid(ctx context.Context, db *pgxpool.Pool, now time.Time, graceDays int, silent bool) error {
	ids, err := updateReturningIDs(ctx, db, sqlExpirePaid, now, graceDays)
	if err != nil {
		return fmt.Errorf("expire paid: %w", err)
	}

	for _, id := range ids {
		if err := endPeriod(ctx, db, id, now, fmt.Sprintf("payment overdue, grace %d days", graceDays), EventExpired); err != nil {
			return err
		}

		if !silent {
			fmt.Fprintf(os.Stderr, "%s: paid period expired: %s\n", LogTag, id)
		}
	}

	return nil
}

func endPeriod(ctx context.Context, db *pgxpool.Pool, id uuid.UUID, now time.Time, info, event string) error {
	tx, err := db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, sqlEndClaims, id, now); err != nil {
		return fmt.Errorf("end claims: %w", err)
	}

	if _, err := tx.Exec(ctx, sqlAddAction, id, "end", info); err != nil {
		return fmt.Errorf("add action: %w", err)
	}

	if _, err := tx.Exec(ctx, sqlQueuePush, id, event); err != nil {
		return fmt.Errorf("queue push: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}

	return nil
}

// queueReminders queues the trial tips, the trial countdown and the paid
// reminder, once per brigade and event.
func queueReminders(ctx context.Context, db *pgxpool.Pool, now time.Time, silent bool) error {
	for _, r := range []struct {
		sql   string
		event string
		days  int
	}{
		{sqlQueueTrialTip, EventTrialDay1, 1},
		{sqlQueueTrialTip, EventTrialDay3, 3},
		{sqlQueueTrialTip, EventTrialDay5, 5},
		{sqlQueueTrialTip, EventTrialDay7, 7},
		{sqlQueueTrialTip, EventTrialDay10, 10},
		{sqlQueueTrialReminder, EventTrial2d, 2},
		{sqlQueueTrialReminder, EventTrial1d, 1},
		{sqlQueuePaidReminder, EventPaid3d, 3},
	} {
		tag, err := db.Exec(ctx, r.sql, r.event, now, r.days)
		if err != nil {
			return fmt.Errorf("queue %s: %w", r.event, err)
		}

		if !silent && tag.RowsAffected() > 0 {
			fmt.Fprintf(os.Stderr, "%s: queued %d new %s notifications\n", LogTag, tag.RowsAffected(), r.event)
		}
	}

	return nil
}

func updateReturningIDs(ctx context.Context, db *pgxpool.Pool, sql string, args ...any) ([]uuid.UUID, error) {
	rows, err := db.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}
	defer rows.Close()

	var ids []uuid.UUID

	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan: %w", err)
		}

		ids = append(ids, id)
	}

	return ids, rows.Err()
}
