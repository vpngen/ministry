// Package prokeys keeps head.brigadier_pro_keys in step with the partner's
// goods of a brigade: one row per PRO good (good_id), with the links decoded
// from good_content. Shared by proctl (by hand) and ckpro (timer).
//
// Reconciliation rules: a good the partner lists is active here (a row we had
// revoked comes back to life, so a revoke that did not take is retried by the
// caller); a good that left the list is marked revoked; goods of other
// products (the VIP subscription and VIP keys) are ignored; a good whose
// content does not decode is still stored with its raw link.
package prokeys

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/vpngen/ministry/internal/billinguser"
	"github.com/vpngen/ministry/internal/partner"
	"github.com/vpngen/ministry/internal/socketkey"
)

// Partner is what the sync needs from the partner client (tests fake it).
type Partner interface {
	Config() partner.Config
	Goods(ctx context.Context, userID uuid.UUID) ([]partner.Good, []byte, error)
	Revoke(ctx context.Context, goodID string) ([]byte, error)
	Issue(ctx context.Context, userID uuid.UUID, productID, requestID string) ([]byte, error)
	LookupUser(ctx context.Context, telegramID string) (*partner.AdminUser, error)
	LookupUserByID(ctx context.Context, userID uuid.UUID) (*partner.AdminUser, error)
	IssueFor(ctx context.Context, telegramID, productID string) (*partner.IssuedGood, []byte, error)
}

// Row is one stored key.
type Row struct {
	KeyID        int64
	Kind         string
	GoodID       string
	ProductID    string
	Link         string
	VLESS        string
	SS           string
	Subscription string
	Note         string
	IssuedAt     time.Time
	ExpiresAt    pgtype.Timestamp
	RevokedAt    pgtype.Timestamp
	SyncedAt     pgtype.Timestamp
}

// Active: listed by the partner and not revoked.
func (r Row) Active() bool {
	return !r.RevokedAt.Valid
}

// Host is the server of the key (from the VLESS link, else the SS link).
func (r Row) Host() string {
	for _, link := range []string{r.VLESS, r.SS} {
		at := strings.Index(link, "@")
		if at < 0 {
			continue
		}

		rest := link[at+1:]
		if end := strings.IndexAny(rest, ":/?#"); end >= 0 {
			rest = rest[:end]
		}

		if rest != "" {
			return rest
		}
	}

	return ""
}

// Report of one sync.
type Report struct {
	Added, Updated, Gone int
	Ignored              []partner.Good // goods of non-PRO products (VIP etc.)
	Undecodable          []string       // good ids whose content did not decode
	Rows                 []Row          // the brigade's rows after the sync
}

const (
	sqlUpsertKey = `
INSERT INTO head.brigadier_pro_keys
	(brigade_id, kind, link, note, good_id, product_id, expires_at, vless, ss, subscription, synced_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, NOW() AT TIME ZONE 'UTC')
ON CONFLICT (brigade_id, good_id) WHERE good_id <> '' DO UPDATE SET
	kind = EXCLUDED.kind,
	link = EXCLUDED.link,
	product_id = EXCLUDED.product_id,
	expires_at = EXCLUDED.expires_at,
	vless = EXCLUDED.vless,
	ss = EXCLUDED.ss,
	subscription = EXCLUDED.subscription,
	synced_at = EXCLUDED.synced_at,
	note = CASE WHEN head.brigadier_pro_keys.revoked_at IS NULL THEN head.brigadier_pro_keys.note
	            ELSE head.brigadier_pro_keys.note || ' | listed again' END,
	revoked_at = NULL
RETURNING key_id, (xmax = 0)
`
	sqlMarkGone = `
UPDATE head.brigadier_pro_keys
SET revoked_at = NOW() AT TIME ZONE 'UTC',
    synced_at = NOW() AT TIME ZONE 'UTC',
    note = CASE WHEN note = '' THEN 'gone from the partner list' ELSE note || ' | gone from the partner list' END
WHERE brigade_id = $1 AND good_id <> '' AND revoked_at IS NULL AND NOT (good_id = ANY($2::text[]))
RETURNING key_id
`
	sqlTouchSync = `
INSERT INTO head.brigadier_pro_keys_sync (brigade_id, synced_at, note)
VALUES ($1, NOW() AT TIME ZONE 'UTC', $2)
ON CONFLICT (brigade_id) DO UPDATE SET synced_at = EXCLUDED.synced_at, note = EXCLUDED.note
`
	sqlListKeys = `
SELECT key_id, kind, good_id, product_id, link, vless, ss, subscription, note, issued_at, expires_at, revoked_at, synced_at
FROM head.brigadier_pro_keys
WHERE brigade_id = $1
ORDER BY key_id
`
	sqlActiveGoods = `
SELECT key_id, good_id
FROM head.brigadier_pro_keys
WHERE brigade_id = $1 AND good_id <> '' AND revoked_at IS NULL
ORDER BY key_id
`
	sqlKeyGood = `
SELECT brigade_id, good_id
FROM head.brigadier_pro_keys
WHERE key_id = $1 AND revoked_at IS NULL
`
	sqlRevokeRow = `
UPDATE head.brigadier_pro_keys
SET revoked_at = NOW() AT TIME ZONE 'UTC',
    note = CASE WHEN $2 = '' THEN note WHEN note = '' THEN 'revoked: ' || $2 ELSE note || ' | revoked: ' || $2 END
WHERE key_id = $1 AND revoked_at IS NULL
`
	sqlAddAction = `
INSERT INTO head.brigadier_pro_actions (brigade_id, event_time, event_name, event_info)
VALUES ($1, clock_timestamp() AT TIME ZONE 'UTC', 'key', $2)
`
	// the request journal: every issue writes "... request <id>)" into event_info
	sqlRequestSeen = `
SELECT 1
FROM head.brigadier_pro_actions
WHERE brigade_id = $1 AND event_name = 'key' AND position($2 in event_info) > 0
LIMIT 1
`
	sqlAddNamedAction = `
INSERT INTO head.brigadier_pro_actions (brigade_id, event_time, event_name, event_info)
VALUES ($1, clock_timestamp() AT TIME ZONE 'UTC', $2, $3)
`
	sqlNamedActionSeen = `
SELECT 1 FROM head.brigadier_pro_actions WHERE brigade_id = $1 AND event_name = $2 LIMIT 1
`
)

// Journal event names shared by ckpro and the prokey verb.
const (
	ActionKeysIncluded = "keys_included" // the included set of a brigade is complete (idempotency mark)
	ActionKeyRequested = "key_requested" // the brigadier asked for an extra key (rate limits count these)
)

var (
	ErrNotFound         = errors.New("key not found or revoked already")
	ErrKeyLimit         = errors.New("key limit reached")
	ErrDuplicateRequest = errors.New("request id already used for this brigade")
)

// AddNamedAction writes a journal row under its own event name (the plain
// key events use 'key').
func AddNamedAction(ctx context.Context, db *pgxpool.Pool, brigadeID uuid.UUID, name, info string) error {
	if _, err := db.Exec(ctx, sqlAddNamedAction, brigadeID, name, info); err != nil {
		return fmt.Errorf("add action %s: %w", name, err)
	}

	return nil
}

// Sync pulls the brigade's goods from the partner and reconciles the rows.
func Sync(ctx context.Context, db *pgxpool.Pool, p Partner, brigadeID uuid.UUID) (*Report, error) {
	cfg := p.Config()

	// the brigade's billing user: its own id, or the one it was bound to
	// (billinguser: one billing user per person at the partner)
	userID, _, err := billinguser.UserOf(ctx, db, cfg, brigadeID)
	if err != nil {
		return nil, err
	}

	goods, _, err := p.Goods(ctx, userID)
	if err != nil {
		_, _ = db.Exec(ctx, sqlTouchSync, brigadeID, truncate("error: "+err.Error(), 200))

		return nil, fmt.Errorf("goods of %s: %w", brigadeID, err)
	}

	rep := &Report{}
	keep := []string{}

	tx, err := db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)

	for _, g := range goods {
		kind, ok := cfg.KindOf(g.ProductID)
		if !ok {
			rep.Ignored = append(rep.Ignored, g)

			continue
		}

		if g.GoodID == "" {
			continue
		}

		keep = append(keep, g.GoodID)

		var vless, ss, sub, note string

		if k, err := socketkey.Decode(g.Content); err != nil {
			rep.Undecodable = append(rep.Undecodable, g.GoodID)
			note = truncate("content not decoded: "+err.Error(), 200)
		} else {
			vless, ss, sub = k.VLESS, k.SS, k.Subscription

			if k.Version != socketkey.SupportedVersion {
				note = fmt.Sprintf("content version %d", k.Version)
			}
		}

		expires := pgtype.Timestamp{}
		if !g.Expiry.IsZero() {
			expires = pgtype.Timestamp{Time: g.Expiry.UTC(), Valid: true}
		}

		var (
			keyID    int64
			inserted bool
		)

		if err := tx.QueryRow(ctx, sqlUpsertKey, brigadeID, kind, g.Content, note, g.GoodID, strings.ToLower(g.ProductID),
			expires, vless, ss, sub).Scan(&keyID, &inserted); err != nil {
			return nil, fmt.Errorf("upsert good %s: %w", g.GoodID, err)
		}

		if inserted {
			rep.Added++

			if _, err := tx.Exec(ctx, sqlAddAction, brigadeID, fmt.Sprintf("key %d (%s) listed by the partner, good %s", keyID, kind, g.GoodID)); err != nil {
				return nil, fmt.Errorf("add action: %w", err)
			}
		} else {
			rep.Updated++
		}
	}

	rows, err := tx.Query(ctx, sqlMarkGone, brigadeID, keep)
	if err != nil {
		return nil, fmt.Errorf("mark gone: %w", err)
	}

	gone, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, fmt.Errorf("mark gone: %w", err)
	}

	rep.Gone = len(gone)

	for _, keyID := range gone {
		if _, err := tx.Exec(ctx, sqlAddAction, brigadeID, fmt.Sprintf("key %d gone from the partner list", keyID)); err != nil {
			return nil, fmt.Errorf("add action: %w", err)
		}
	}

	if _, err := tx.Exec(ctx, sqlTouchSync, brigadeID, fmt.Sprintf("ok: %d goods, %d pro", len(goods), len(keep))); err != nil {
		return nil, fmt.Errorf("touch sync: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}

	rep.Rows, err = List(ctx, db, brigadeID)
	if err != nil {
		return nil, err
	}

	return rep, nil
}

// List returns the stored rows of a brigade.
func List(ctx context.Context, db *pgxpool.Pool, brigadeID uuid.UUID) ([]Row, error) {
	rows, err := db.Query(ctx, sqlListKeys, brigadeID)
	if err != nil {
		return nil, fmt.Errorf("list keys: %w", err)
	}

	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Row, error) {
		var k Row

		err := r.Scan(&k.KeyID, &k.Kind, &k.GoodID, &k.ProductID, &k.Link, &k.VLESS, &k.SS, &k.Subscription, &k.Note,
			&k.IssuedAt, &k.ExpiresAt, &k.RevokedAt, &k.SyncedAt)

		return k, err
	})
}

// RevokeKey revokes one stored key at the partner (unless local) and marks the
// row. Returns the brigade id of the key.
func RevokeKey(ctx context.Context, db *pgxpool.Pool, p Partner, keyID int64, reason string, local bool) (uuid.UUID, error) {
	var (
		brigadeID uuid.UUID
		goodID    string
	)

	if err := db.QueryRow(ctx, sqlKeyGood, keyID).Scan(&brigadeID, &goodID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, fmt.Errorf("key %d: %w", keyID, ErrNotFound)
		}

		return uuid.Nil, fmt.Errorf("key %d: %w", keyID, err)
	}

	if !local && goodID != "" {
		if p == nil {
			return brigadeID, fmt.Errorf("key %d has good %s: partner not configured (use -local to mark only)", keyID, goodID)
		}

		if _, err := p.Revoke(ctx, goodID); err != nil {
			return brigadeID, fmt.Errorf("key %d good %s: %w", keyID, goodID, err)
		}
	}

	if _, err := db.Exec(ctx, sqlRevokeRow, keyID, reason); err != nil {
		return brigadeID, fmt.Errorf("mark key %d: %w", keyID, err)
	}

	where := "at the partner"
	if local || goodID == "" {
		where = "locally"
	}

	if _, err := db.Exec(ctx, sqlAddAction, brigadeID, fmt.Sprintf("key %d revoked %s: %s", keyID, where, reason)); err != nil {
		return brigadeID, fmt.Errorf("add action: %w", err)
	}

	return brigadeID, nil
}

// RevokeAll revokes every active partner key of a brigade, one by one; a
// failure is reported and the rest is still tried, so the caller can retry
// the leftovers on its next run.
func RevokeAll(ctx context.Context, db *pgxpool.Pool, p Partner, brigadeID uuid.UUID, reason string) (int, error) {
	rows, err := db.Query(ctx, sqlActiveGoods, brigadeID)
	if err != nil {
		return 0, fmt.Errorf("active goods: %w", err)
	}

	type kg struct {
		id   int64
		good string
	}

	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (kg, error) {
		var k kg

		return k, r.Scan(&k.id, &k.good)
	})
	if err != nil {
		return 0, fmt.Errorf("active goods: %w", err)
	}

	var (
		done int
		errs []error
	)

	for _, k := range list {
		if _, err := RevokeKey(ctx, db, p, k.id, reason, false); err != nil {
			errs = append(errs, err)

			continue
		}

		done++
	}

	return done, errors.Join(errs...)
}

// IssueKey asks the partner for one key of a kind and syncs; without an issue
// endpoint it returns partner.ErrNoIssueEndpoint and the hint of what to add
// by hand. The brigade's active keys are re-read from the partner first and
// the per-brigade cap (Config.MaxActiveKeys) is enforced here, the single
// gate every caller (proctl, ckpro, the bot verb) goes through.
func IssueKey(ctx context.Context, db *pgxpool.Pool, p Partner, brigadeID uuid.UUID, kind, requestID string) (*Report, error) {
	cfg := p.Config()

	productID, err := cfg.ProductFor(kind)
	if err != nil {
		return nil, err
	}

	userID, _, err := billinguser.UserOf(ctx, db, cfg, brigadeID)
	if err != nil {
		return nil, err
	}

	if cfg.IssueURL == "" {
		return nil, fmt.Errorf("issue %s (product %s) for user %s: %w", kind, productID, userID, partner.ErrNoIssueEndpoint)
	}

	before, err := Sync(ctx, db, p, brigadeID)
	if err != nil {
		return nil, fmt.Errorf("sync before issue: %w", err)
	}

	if n := activeCount(before.Rows); cfg.MaxActiveKeys > 0 && n >= cfg.MaxActiveKeys {
		return before, fmt.Errorf("%w: brigade %s holds %d active keys, cap %d", ErrKeyLimit, brigadeID, n, cfg.MaxActiveKeys)
	}

	if _, err := p.Issue(ctx, userID, productID, requestID); err != nil {
		return nil, fmt.Errorf("issue %s (product %s) for user %s: %w", kind, productID, userID, err)
	}

	if _, err := db.Exec(ctx, sqlAddAction, brigadeID, fmt.Sprintf("key %s issued at the partner (product %s, request %s)", kind, productID, requestID)); err != nil {
		return nil, fmt.Errorf("add action: %w", err)
	}

	return Sync(ctx, db, p, brigadeID)
}

// Issued is the outcome of IssueKeyFor.
type Issued struct {
	Key       *socketkey.Key // the key as the billing admin answered it (nil when its content did not decode)
	DecodeErr string         // why the content did not decode, if it did not
	UserDB    int64          // billing user_db_id the good was attached to
	Report    *Report        // the goods sync right after the creation (nil when that sync failed)
	SyncErr   string         // why that sync failed, if it did
	Stored    bool           // the new good is already a row of brigadier_pro_keys (the sync saw it)
}

// userResolver finds the brigade's billing user at the partner; the issue
// paths differ only here: by the Telegram id the bot passes, or by the
// brigade's billing user id. Both make sure the user is the brigade's.
type userResolver func(ctx context.Context, db *pgxpool.Pool, p Partner, cfg partner.Config, brigadeID uuid.UUID) (*partner.AdminUser, error)

// byTelegramID asks who holds the Telegram id. The partner keeps one billing
// user per person, bound by the first reserve ever made for them, so a brigade
// that is not bound yet and finds its Telegram id on another user has no user
// of its own and never will: it is bound to that user here and lives there
// from now on (billinguser). A brigade already bound to a different user than
// the holder means the partner moved the Telegram id: refused, by hand.
func byTelegramID(telegramID string) userResolver {
	return func(ctx context.Context, db *pgxpool.Pool, p Partner, cfg partner.Config, brigadeID uuid.UUID) (*partner.AdminUser, error) {
		user, err := p.LookupUser(ctx, telegramID)
		if err != nil {
			return nil, fmt.Errorf("billing user of brigade %s: %w", brigadeID, err)
		}

		want, bound, err := billinguser.UserOf(ctx, db, cfg, brigadeID)
		if err != nil {
			return nil, err
		}

		if user.UserID == want {
			return user, nil
		}

		if bound {
			return nil, fmt.Errorf("%w: brigade %s is bound to billing user %s, the Telegram id is on %s (db %d, since %s)",
				partner.ErrBillingUserMismatch, brigadeID, want, user.UserID, user.DBID, user.Created)
		}

		if _, err := billinguser.Bind(ctx, db, cfg, brigadeID, user.UserID, billinguser.SourceKeys); err != nil {
			return nil, err
		}

		if _, err := db.Exec(ctx, sqlAddAction, brigadeID,
			fmt.Sprintf("billing user bound to %s (db %d, since %s) by the Telegram id; the brigade's own id %s has no user at the partner", user.UserID, user.DBID, user.Created, want)); err != nil {
			return nil, fmt.Errorf("add action: %w", err)
		}

		return user, nil
	}
}

// byBrigadeID needs no Telegram id from the caller: the admin API filters
// users by user_id (probe of 2026-12-21), the Telegram id comes back in the
// answer and is used for the create call only, never stored.
func byBrigadeID() userResolver {
	return func(ctx context.Context, db *pgxpool.Pool, p Partner, cfg partner.Config, brigadeID uuid.UUID) (*partner.AdminUser, error) {
		want, _, err := billinguser.UserOf(ctx, db, cfg, brigadeID)
		if err != nil {
			return nil, err
		}

		user, err := p.LookupUserByID(ctx, want)
		if err != nil {
			return nil, fmt.Errorf("billing user of brigade %s: %w", brigadeID, err)
		}

		if user.UserID != want {
			return nil, fmt.Errorf("%w: asked for %s, the partner answered %s (db %d)", partner.ErrBillingUserMismatch, want, user.UserID, user.DBID)
		}

		if strings.TrimSpace(user.TelegramID) == "" {
			return nil, fmt.Errorf("%w: billing user %s (db %d)", partner.ErrNoTelegramID, want, user.DBID)
		}

		return user, nil
	}
}

// IssueKeyFor creates one extra key through the billing admin API for the
// brigade whose brigadier's Telegram id the bot passes (the id serves the
// partner calls only and is written nowhere). Checks in order: product, admin
// style, request id unused, the cap after a sync, the billing user is the
// brigade's. The created key is decoded and stored at once; the good_id is
// attached by the sync that follows.
func IssueKeyFor(ctx context.Context, db *pgxpool.Pool, p Partner, brigadeID uuid.UUID, kind, requestID, telegramID string) (*Issued, error) {
	return issueKey(ctx, db, p, brigadeID, kind, requestID, byTelegramID(telegramID))
}

// IssueKeyForBrigade is IssueKeyFor without a Telegram id: the billing user is
// found by the brigade's own user id. For callers that know only the brigade:
// proctl by hand, the keydesk node.
func IssueKeyForBrigade(ctx context.Context, db *pgxpool.Pool, p Partner, brigadeID uuid.UUID, kind, requestID string) (*Issued, error) {
	return issueKey(ctx, db, p, brigadeID, kind, requestID, byBrigadeID())
}

func issueKey(ctx context.Context, db *pgxpool.Pool, p Partner, brigadeID uuid.UUID, kind, requestID string, resolve userResolver) (*Issued, error) {
	cfg := p.Config()

	productID, err := cfg.ProductFor(kind)
	if err != nil {
		return nil, err
	}

	if cfg.IssueStyle() != partner.IssueStyleAdmin {
		return nil, partner.ErrNoAdminAPI
	}

	if requestID == "" {
		return nil, fmt.Errorf("%w: empty request id", partner.ErrBadConfig)
	}

	var seen int

	switch err := db.QueryRow(ctx, sqlRequestSeen, brigadeID, "request "+requestID+")").Scan(&seen); {
	case err == nil:
		return nil, fmt.Errorf("%w: %s", ErrDuplicateRequest, requestID)
	case !errors.Is(err, pgx.ErrNoRows):
		return nil, fmt.Errorf("request journal: %w", err)
	}

	before, err := Sync(ctx, db, p, brigadeID)
	if err != nil {
		return nil, fmt.Errorf("sync before issue: %w", err)
	}

	if n := activeCount(before.Rows); cfg.MaxActiveKeys > 0 && n >= cfg.MaxActiveKeys {
		return nil, fmt.Errorf("%w: brigade %s holds %d active keys, cap %d", ErrKeyLimit, brigadeID, n, cfg.MaxActiveKeys)
	}

	user, err := resolve(ctx, db, p, cfg, brigadeID)
	if err != nil {
		return nil, err
	}

	good, _, err := p.IssueFor(ctx, user.TelegramID, productID)
	if err != nil {
		return nil, fmt.Errorf("issue %s (product %s) for brigade %s: %w", kind, productID, brigadeID, err)
	}

	out := &Issued{UserDB: user.DBID}

	key, err := socketkey.DecodeJSON([]byte(good.Content))
	if err != nil {
		// the goods list hands out the page link form; accept it here too
		if k2, err2 := socketkey.Decode(good.Content); err2 == nil {
			key, err = k2, nil
		}
	}

	if err != nil {
		out.DecodeErr = err.Error()
	} else {
		out.Key = key
	}

	if _, err := db.Exec(ctx, sqlAddAction, brigadeID,
		fmt.Sprintf("key %s created via the billing admin on user db %d (product %s, request %s)", kind, user.DBID, productID, requestID)); err != nil {
		return out, fmt.Errorf("add action: %w", err)
	}

	rep, err := Sync(ctx, db, p, brigadeID)
	if err != nil {
		out.SyncErr = err.Error()

		return out, nil
	}

	out.Report = rep

	if key != nil {
		for _, r := range rep.Rows {
			if r.Active() && ((key.VLESS != "" && r.VLESS == key.VLESS) || (key.VLESS == "" && key.SS != "" && r.SS == key.SS)) {
				out.Stored = true

				break
			}
		}
	}

	return out, nil
}

// IncludedReport is the outcome of IssueIncludedFor.
type IncludedReport struct {
	Issued, Had int  // created by this call, already there before it
	Complete    bool // the set reached count (or was complete before)
	Before      bool // the keys_included mark existed before the call: nothing was done
}

// IssueIncludedFor gives a brigade its included set through the billing admin
// API: count keys of kind, once per brigade (journal mark ActionKeysIncluded).
// Keys the partner already lists count towards the set (a VIP brigade may hold
// some). Request ids are "<brigade>-included-<n>", so a retry after a crash
// between a creation and the mark never doubles a key (ErrDuplicateRequest
// counts as "had"). A partner refusal returns the error with the partial
// report; the mark is written only when the set is complete.
func IssueIncludedFor(ctx context.Context, db *pgxpool.Pool, p Partner, brigadeID uuid.UUID, telegramID, kind string, count int) (*IncludedReport, error) {
	return issueIncluded(ctx, db, p, brigadeID, kind, count, byTelegramID(telegramID))
}

// IssueIncludedForBrigade is IssueIncludedFor without a Telegram id (see
// IssueKeyForBrigade): for brigades switched on by hand with proon.
func IssueIncludedForBrigade(ctx context.Context, db *pgxpool.Pool, p Partner, brigadeID uuid.UUID, kind string, count int) (*IncludedReport, error) {
	return issueIncluded(ctx, db, p, brigadeID, kind, count, byBrigadeID())
}

func issueIncluded(ctx context.Context, db *pgxpool.Pool, p Partner, brigadeID uuid.UUID, kind string, count int, resolve userResolver) (*IncludedReport, error) {
	rep := &IncludedReport{}

	var one int

	switch err := db.QueryRow(ctx, sqlNamedActionSeen, brigadeID, ActionKeysIncluded).Scan(&one); {
	case err == nil:
		rows, err := List(ctx, db, brigadeID)
		if err != nil {
			return nil, err
		}

		rep.Had = activeCount(rows)
		rep.Complete = true
		rep.Before = true

		return rep, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return nil, fmt.Errorf("journal: %w", err)
	}

	before, err := Sync(ctx, db, p, brigadeID)
	if err != nil {
		return nil, fmt.Errorf("sync before the included set: %w", err)
	}

	rep.Had = activeCount(before.Rows)

	for i := rep.Had; i < count; i++ {
		_, err := issueKey(ctx, db, p, brigadeID, kind, fmt.Sprintf("%s-included-%d", brigadeID, i), resolve)

		switch {
		case errors.Is(err, ErrDuplicateRequest):
			rep.Had++

			continue
		case errors.Is(err, ErrKeyLimit):
			return rep, err
		case err != nil:
			return rep, err
		}

		rep.Issued++
	}

	if rep.Had+rep.Issued < count {
		return rep, fmt.Errorf("%w: included set incomplete, %d of %d", ErrKeyLimit, rep.Had+rep.Issued, count)
	}

	rep.Complete = true

	if err := AddNamedAction(ctx, db, brigadeID, ActionKeysIncluded,
		fmt.Sprintf("included set complete: %d issued, %d already there (%s)", rep.Issued, rep.Had, kind)); err != nil {
		return rep, err
	}

	return rep, nil
}

func activeCount(rows []Row) (n int) {
	for _, r := range rows {
		if r.Active() && r.GoodID != "" {
			n++
		}
	}

	return n
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}

	return s[:n]
}
