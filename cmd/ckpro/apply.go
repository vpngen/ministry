package main

import (
	"context"
	"encoding/base32"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/vpngen/ministry/internal/core"
	"golang.org/x/crypto/ssh"
)

const (
	// Rows the node does not reflect yet. Deleted brigades are skipped: the
	// node is gone, delete_brigadier.sh handles their rows.
	// bu.user_id: the billing user the brigade is bound to (billinguser), when
	// not its own id; the node needs it to list the brigade's keys at the partner.
	sqlPending = `
SELECT bp.brigade_id, bp.state, bp.trial_until, bp.paid_until, bu.user_id
FROM head.brigadier_pro bp
LEFT JOIN head.deleted_brigadiers d ON d.brigade_id = bp.brigade_id
LEFT JOIN head.brigadier_billing_users bu ON bu.brigade_id = bp.brigade_id
WHERE bp.finalizer = false AND bp.state <> 'none' AND d.brigade_id IS NULL
ORDER BY bp.update_time
`
	sqlSetFinalizer = `
UPDATE head.brigadier_pro
SET finalizer = true
WHERE brigade_id = $1 AND state = $2
`
)

type pending struct {
	BrigadeID   uuid.UUID
	State       string
	TrialUntil  pgtype.Timestamp
	PaidUntil   pgtype.Timestamp
	BillingUser pgtype.UUID // bound billing user (billinguser), invalid = the brigade's own id
}

// nodeCommand - what the realm relays to the node (dc-mgmt turnon-pro, keydesk turnon-pro).
func (p pending) nodeCommand() string {
	bid := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(p.BrigadeID[:])

	switch p.State {
	case "trial":
		return fmt.Sprintf("proon -id %s -state trial%s%s", bid, untilArg(p.TrialUntil), userArg(p.BillingUser))
	case "paid":
		return fmt.Sprintf("proon -id %s -state paid%s%s", bid, untilArg(p.PaidUntil), userArg(p.BillingUser))
	default: // expired, cancelled
		return fmt.Sprintf("prooff -id %s -state %s", bid, p.State)
	}
}

// userArg - the bound billing user for the node (keydesk turnon-pro -user);
// nothing for a brigade on its own id, and the node then clears any override.
func userArg(u pgtype.UUID) string {
	if !u.Valid {
		return ""
	}

	return " -user " + uuid.UUID(u.Bytes).String()
}

func untilArg(ts pgtype.Timestamp) string {
	if !ts.Valid {
		return ""
	}

	return " -until " + ts.Time.UTC().Format(time.RFC3339)
}

// applyToNodes relays every pending row to its realm; a failure is logged and
// retried on the next run, like vipon in ckvip.
func applyToNodes(ctx context.Context, db *pgxpool.Pool, sshconf *ssh.ClientConfig, mock, silent bool) error {
	rows, err := db.Query(ctx, sqlPending)
	if err != nil {
		return fmt.Errorf("query pending: %w", err)
	}

	var list []pending

	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.BrigadeID, &p.State, &p.TrialUntil, &p.PaidUntil, &p.BillingUser); err != nil {
			rows.Close()

			return fmt.Errorf("scan pending: %w", err)
		}

		list = append(list, p)
	}

	rows.Close()

	if err := rows.Err(); err != nil {
		return fmt.Errorf("pending rows: %w", err)
	}

	for _, p := range list {
		cmd := p.nodeCommand()

		if !mock {
			addr, err := brigadeRealm(ctx, db, p.BrigadeID)
			if err != nil {
				fmt.Fprintf(os.Stderr, "%s: %s: realm: %s\n", LogTag, p.BrigadeID, err)

				continue
			}

			if err := callRealm(ctx, sshconf, LogTag, addr, cmd); err != nil {
				fmt.Fprintf(os.Stderr, "%s: %s: %s: %s\n", LogTag, p.BrigadeID, cmd, err)

				continue
			}
		}

		tx, err := db.Begin(ctx)
		if err != nil {
			return fmt.Errorf("begin: %w", err)
		}

		if _, err := tx.Exec(ctx, sqlSetFinalizer, p.BrigadeID, p.State); err != nil {
			tx.Rollback(ctx)

			return fmt.Errorf("set finalizer: %w", err)
		}

		if _, err := tx.Exec(ctx, sqlAddAction, p.BrigadeID, "node", cmd); err != nil {
			tx.Rollback(ctx)

			return fmt.Errorf("add action: %w", err)
		}

		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit: %w", err)
		}

		if !silent {
			fmt.Fprintf(os.Stderr, "%s: applied: %s\n", LogTag, cmd)
		}
	}

	return nil
}

var errRealmInactive = errors.New("realm is inactive")

func brigadeRealm(ctx context.Context, db *pgxpool.Pool, brigadeID uuid.UUID) (addr netipAddrPort, err error) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return addr, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)

	_, addr, active, err := core.FetchBrigadeRealm(ctx, tx, brigadeID)
	if err != nil {
		return addr, fmt.Errorf("fetch realm: %w", err)
	}

	if !active {
		return addr, errRealmInactive
	}

	return addr, nil
}
