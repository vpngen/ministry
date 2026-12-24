// Package billinguser answers "which billing user at the partner is this
// brigade's" (head.brigadier_billing_users, patch 031).
//
// By default a brigade's billing user is its own id run through the partner
// obfuscation (partner.Config.UserID). The partner keeps one billing user per
// Telegram id for life, bound by the first /reserve ever made for that
// person, so a later brigade of the same person never gets a user of its own:
// its payments land on that first user, and keys for it can only be issued
// there. Instead of fighting that, the ministry records the user a brigade
// lives on and uses it everywhere it talks to the partner (keys sync and
// issue, the billing feed, reserve). A row exists only when the user is not
// the brigade's own id.
package billinguser

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vpngen/ministry/internal/partner"
)

// Sources, for the row and the journal: who learned the binding.
const (
	SourceReserve = "reserve" // the bot's reservebrigade (after the PRO claim, before pay pushes)
	SourceKeys    = "prokey"  // a key issue that found the Telegram id on another user
	SourceHand    = "proctl"  // by hand
)

const (
	sqlUserOf = `
SELECT user_id FROM head.brigadier_billing_users WHERE brigade_id = $1
`
	sqlBrigadeOf = `
SELECT brigade_id FROM head.brigadier_billing_users WHERE user_id = $1 ORDER BY bound_at DESC LIMIT 1
`
	sqlBind = `
INSERT INTO head.brigadier_billing_users (brigade_id, user_id, source)
VALUES ($1, $2, $3)
ON CONFLICT (brigade_id) DO UPDATE SET user_id = EXCLUDED.user_id, source = EXCLUDED.source, bound_at = NOW() AT TIME ZONE 'UTC'
`
	sqlUnbind = `
DELETE FROM head.brigadier_billing_users WHERE brigade_id = $1
`
	// The node learns the billing user through ckpro's proon relay (-user):
	// a changed binding asks for one more relay of the current active state.
	sqlRelayAgain = `
UPDATE head.brigadier_pro SET finalizer = false WHERE brigade_id = $1 AND state IN ('trial', 'paid')
`
)

// Querier is what the functions need from a pool or a transaction.
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Lookup is the partner call Resolve needs (partner.Client, or a fake).
type Lookup interface {
	LookupUser(ctx context.Context, telegramID string) (*partner.AdminUser, error)
}

// UserOf is the billing user of the brigade: the bound one, else the
// brigade's own id. bound says which.
func UserOf(ctx context.Context, q Querier, cfg partner.Config, brigadeID uuid.UUID) (user uuid.UUID, bound bool, err error) {
	switch err := q.QueryRow(ctx, sqlUserOf, brigadeID).Scan(&user); {
	case err == nil:
		return user, true, nil
	case errors.Is(err, pgx.ErrNoRows):
		return cfg.UserID(brigadeID), false, nil
	default:
		return uuid.Nil, false, fmt.Errorf("billing user of %s: %w", brigadeID, err)
	}
}

// BrigadeOf is the brigade a billing user belongs to: the brigade bound to it
// (the newest binding when several), else the user id run back through the
// obfuscation, which may or may not be a brigade of ours.
func BrigadeOf(ctx context.Context, q Querier, cfg partner.Config, userID uuid.UUID) (brigade uuid.UUID, bound bool, err error) {
	switch err := q.QueryRow(ctx, sqlBrigadeOf, userID).Scan(&brigade); {
	case err == nil:
		return brigade, true, nil
	case errors.Is(err, pgx.ErrNoRows):
		return cfg.UserID(userID), false, nil
	default:
		return uuid.Nil, false, fmt.Errorf("brigade of billing user %s: %w", userID, err)
	}
}

// Bind records that the brigade lives on the user. Binding a brigade to its
// own id removes the row instead (back to the default); wrote says whether a
// row exists afterwards.
func Bind(ctx context.Context, q Querier, cfg partner.Config, brigadeID, userID uuid.UUID, source string) (wrote bool, err error) {
	if userID == uuid.Nil {
		return false, fmt.Errorf("bind %s: empty user id", brigadeID)
	}

	if userID == cfg.UserID(brigadeID) {
		return false, Unbind(ctx, q, brigadeID)
	}

	if _, err := q.Exec(ctx, sqlBind, brigadeID, userID, source); err != nil {
		return false, fmt.Errorf("bind %s to %s: %w", brigadeID, userID, err)
	}

	if _, err := q.Exec(ctx, sqlRelayAgain, brigadeID); err != nil {
		return true, fmt.Errorf("relay after bind %s: %w", brigadeID, err)
	}

	return true, nil
}

// Unbind drops the row: the brigade is on its own id again (and the node is
// told so by the next relay).
func Unbind(ctx context.Context, q Querier, brigadeID uuid.UUID) error {
	if _, err := q.Exec(ctx, sqlUnbind, brigadeID); err != nil {
		return fmt.Errorf("unbind %s: %w", brigadeID, err)
	}

	if _, err := q.Exec(ctx, sqlRelayAgain, brigadeID); err != nil {
		return fmt.Errorf("relay after unbind %s: %w", brigadeID, err)
	}

	return nil
}

// Resolution is what Resolve found out.
type Resolution struct {
	User    uuid.UUID // the billing user to use for the brigade
	Bound   bool      // the user is not the brigade's own id
	Learned bool      // this call wrote the binding
	Exists  bool      // the partner has this user (false: nobody reserved this Telegram id yet)
}

// Resolve finds the brigade's billing user with the person's raw Telegram id:
// a recorded binding wins; otherwise the partner is asked who holds the
// Telegram id. Nobody: the brigade's own id, not yet at the partner (the
// caller may reserve it). The brigade's own id: the default. Another user:
// the brigade is bound to it (and that is written with source). A partner
// failure other than "no such user" is returned as is: the caller decides
// whether to fall back to the default.
func Resolve(ctx context.Context, q Querier, cfg partner.Config, lk Lookup, brigadeID uuid.UUID, telegramID, source string) (Resolution, error) {
	user, bound, err := UserOf(ctx, q, cfg, brigadeID)
	if err != nil {
		return Resolution{}, err
	}

	if bound {
		return Resolution{User: user, Bound: true, Exists: true}, nil
	}

	own := cfg.UserID(brigadeID)

	holder, err := lk.LookupUser(ctx, telegramID)
	switch {
	case errors.Is(err, partner.ErrNoBillingUser):
		return Resolution{User: own}, nil
	case err != nil:
		return Resolution{User: own}, fmt.Errorf("billing user of Telegram id for %s: %w", brigadeID, err)
	}

	if holder.UserID == own {
		return Resolution{User: own, Exists: true}, nil
	}

	if _, err := Bind(ctx, q, cfg, brigadeID, holder.UserID, source); err != nil {
		return Resolution{User: own}, err
	}

	return Resolution{User: holder.UserID, Bound: true, Learned: true, Exists: true}, nil
}
