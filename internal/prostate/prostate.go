// Package prostate switches a brigade's PRO state the same way for every
// caller: proctl by hand, ckpro from the partner's billing feed. One
// transaction with the journal row; finalizer false so ckpro's node step
// relays the change (proon -state paid -until) on its next run.
package prostate

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const (
	sqlCurrent = `
SELECT state, paid_until FROM head.brigadier_pro WHERE brigade_id = $1 FOR UPDATE
`
	sqlPaid = `
INSERT INTO head.brigadier_pro (brigade_id, state, trial_until, paid_until, finalizer, reason)
VALUES ($1, 'paid', NULL, $2, false, $3)
ON CONFLICT (brigade_id) DO UPDATE SET
	state = 'paid', trial_until = NULL, paid_until = EXCLUDED.paid_until, finalizer = false, reason = EXCLUDED.reason
`
	sqlEndClaims = `
UPDATE head.pro_trial_claims
SET ended_at = NOW() AT TIME ZONE 'UTC'
WHERE brigade_id = $1 AND ended_at IS NULL
`
	sqlAddAction = `
INSERT INTO head.brigadier_pro_actions (brigade_id, event_time, event_name, event_info)
VALUES ($1, clock_timestamp() AT TIME ZONE 'UTC', $2, $3)
`
)

// EventPaid is the journal event of a switch to paid.
const EventPaid = "paid"

// Previous is what the row said before a switch; State "" = there was no row.
type Previous struct {
	State     string
	PaidUntil pgtype.Timestamp
}

// SetPaid makes the brigade paid until `until` (NULL = open-ended), closes
// its trial claims and writes the journal row; the caller owns the
// transaction. The previous state tells a first payment from a renewal.
func SetPaid(ctx context.Context, tx pgx.Tx, brigadeID uuid.UUID, until pgtype.Timestamp, reason, info string) (Previous, error) {
	var prev Previous

	switch err := tx.QueryRow(ctx, sqlCurrent, brigadeID).Scan(&prev.State, &prev.PaidUntil); {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return prev, fmt.Errorf("current state: %w", err)
	}

	if _, err := tx.Exec(ctx, sqlPaid, brigadeID, until, reason); err != nil {
		return prev, fmt.Errorf("set paid: %w", err)
	}

	if _, err := tx.Exec(ctx, sqlEndClaims, brigadeID); err != nil {
		return prev, fmt.Errorf("end claims: %w", err)
	}

	if _, err := tx.Exec(ctx, sqlAddAction, brigadeID, EventPaid, info); err != nil {
		return prev, fmt.Errorf("add action: %w", err)
	}

	return prev, nil
}
