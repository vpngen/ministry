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
	"github.com/vpngen/ministry/internal/partner"
	"github.com/vpngen/ministry/internal/prokeys"
)

const (
	sqlOwner = `
SELECT 1 FROM head.pro_telegram_ids WHERE brigade_id = $1 AND telegram_id = $2
`
	sqlByChat = `
SELECT brigade_id FROM head.pro_telegram_ids WHERE telegram_id = $1 ORDER BY update_time DESC
`
	sqlState = `
SELECT bp.state, (d.brigade_id IS NOT NULL)
FROM head.brigadier_pro bp
LEFT JOIN head.deleted_brigadiers d ON d.brigade_id = bp.brigade_id
WHERE bp.brigade_id = $1
`
	sqlRequestsSince = `
SELECT count(*), min(event_time), max(event_time)
FROM head.brigadier_pro_actions
WHERE brigade_id = $1 AND event_name = $2 AND event_time > $3
`
	// active partner keys of one kind, as last synced from the partner
	sqlActiveKindCount = `
SELECT count(*)
FROM head.brigadier_pro_keys
WHERE brigade_id = $1 AND kind = $2 AND good_id <> '' AND revoked_at IS NULL
`
)

// run decides and acts; every outcome is an answer, only infrastructure
// failures are 500.
func run(ctx context.Context, db *pgxpool.Pool, p prokeys.Partner, cfg config, a args, now time.Time) answer {
	var (
		id   uuid.UUID
		answ answer
	)

	if a.node {
		id, answ = resolveNodeBrigade(ctx, db, cfg, a)
	} else {
		id, answ = resolveBrigade(ctx, db, cfg, a)
	}

	if answ.Code != 0 {
		return answ
	}

	out := cfg.obfuscate(id).String()

	var (
		state   string
		deleted bool
	)

	switch err := db.QueryRow(ctx, sqlState, id).Scan(&state, &deleted); {
	case errors.Is(err, pgx.ErrNoRows):
		return answer{Code: 404, Status: statusNotFound, BrigadeID: out, Message: "brigade has no PRO record"}
	case err != nil:
		return answer{Code: 500, Status: statusError, BrigadeID: out, Message: "pro state: " + err.Error()}
	case deleted:
		return answer{Code: 410, Status: statusDeleted, BrigadeID: out, Message: "brigade deleted"}
	}

	if a.action == actionRevoke {
		return revokeKey(ctx, db, p, a, id, out)
	}

	if a.included {
		return includedSet(ctx, db, p, cfg, a, id, out, state)
	}

	return extraKey(ctx, db, p, cfg, a, id, out, state, now)
}

// resolveBrigade takes -bid when given (the chat must own it), else the chat's
// only PRO brigade.
func resolveBrigade(ctx context.Context, db *pgxpool.Pool, cfg config, a args) (uuid.UUID, answer) {
	if a.bid != uuid.Nil {
		id := cfg.obfuscate(a.bid)

		var one int

		switch err := db.QueryRow(ctx, sqlOwner, id, a.tgid).Scan(&one); {
		case errors.Is(err, pgx.ErrNoRows):
			return uuid.Nil, answer{Code: 403, Status: statusNotOwner, BrigadeID: a.bid.String(), Message: "this chat does not own the brigade"}
		case err != nil:
			return uuid.Nil, answer{Code: 500, Status: statusError, Message: "owner: " + err.Error()}
		}

		return id, answer{}
	}

	rows, err := db.Query(ctx, sqlByChat, a.tgid)
	if err != nil {
		return uuid.Nil, answer{Code: 500, Status: statusError, Message: "brigades of chat: " + err.Error()}
	}

	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return uuid.Nil, answer{Code: 500, Status: statusError, Message: "brigades of chat: " + err.Error()}
	}

	switch len(ids) {
	case 0:
		return uuid.Nil, answer{Code: 403, Status: statusNotOwner, Message: "no PRO brigade for this chat"}
	case 1:
		return ids[0], answer{}
	default:
		return uuid.Nil, answer{Code: 400, Status: statusBadArgs, Message: fmt.Sprintf("%d PRO brigades for this chat, pass -bid", len(ids))}
	}
}

// extraKey: one more key for an active brigade, within the cap of the kind
// and the request limits. Paid: billed by the day from the invoice, at most
// PRO_PAID_MAX_* keys of the kind in all (2026-12-24: 200 and 200; the cap
// bounds what a leaked keydesk token or a runaway brigadier can cost). Trial:
// free, within the per-kind trial cap (decision 39: the guide tells
// brigadiers to hand out test keys; the cap bounds what one trial costs us at
// the partner).
func extraKey(ctx context.Context, db *pgxpool.Pool, p prokeys.Partner, cfg config, a args, id uuid.UUID, out, state string, now time.Time) answer {
	switch state {
	case "paid":
		if answ, capped := paidCapped(ctx, db, cfg, a.kind, id, out); capped {
			return answ
		}
	case "trial":
		if answ, capped := trialCapped(ctx, db, cfg, a.kind, id, out); capped {
			return answ
		}
	default:
		return answer{Code: 409, Status: statusNotPaid, BrigadeID: out, Message: "extra keys need an active PRO; the brigade is " + state}
	}

	if until, ok := rateLimited(ctx, db, cfg, id, now); ok {
		return answer{Code: 429, Status: statusRateLimited, BrigadeID: out, Until: until.Format(time.RFC3339),
			Message: "too many key requests, next one at " + until.Format(time.RFC3339)}
	}

	if a.node {
		if until, ok := realmLimited(ctx, db, cfg, a.realm, now); ok {
			return answer{Code: 429, Status: statusRateLimited, BrigadeID: out, Until: until.Format(time.RFC3339),
				Message: "too many key requests from this node, next one at " + until.Format(time.RFC3339)}
		}
	}

	// counted before the attempt: a failing partner must not grant unlimited retries
	if err := prokeys.AddNamedAction(ctx, db, id, prokeys.ActionKeyRequested, requestInfo(a)); err != nil {
		return answer{Code: 500, Status: statusError, BrigadeID: out, Message: err.Error()}
	}

	var (
		res *prokeys.Issued
		err error
	)

	if a.node {
		res, err = prokeys.IssueKeyForBrigade(ctx, db, p, id, a.kind, a.request)
	} else {
		res, err = prokeys.IssueKeyFor(ctx, db, p, id, a.kind, a.request, a.tg)
	}

	if err != nil {
		return partnerFailure(err, out)
	}

	return issuedAnswer(out, a.kind, res)
}

// trialLimit: how many keys of the kind a trial brigade holds beyond the
// included set, and the cap for that kind. The included keys are of
// cfg.includedKind, so they do not count against it.
func trialLimit(cfg config, kind string, active int) (extra, max int) {
	max = cfg.trialMaxBasic
	if kind == partner.KindUnlim {
		max = cfg.trialMaxUnlim
	}

	extra = active
	if kind == cfg.includedKind {
		extra -= cfg.included
	}

	if extra < 0 {
		extra = 0
	}

	return extra, max
}

// paidLimit: how many keys of the kind a paid brigade may hold in all; the
// included set counts, it is of one of the kinds like any other key.
func paidLimit(cfg config, kind string) int {
	if kind == partner.KindUnlim {
		return cfg.paidMaxUnlim
	}

	return cfg.paidMaxBasic
}

// activeKind counts the brigade's active partner keys of the kind, as last
// synced from the partner (refreshed by every issue and by ckpro).
func activeKind(ctx context.Context, db *pgxpool.Pool, id uuid.UUID, kind string) (int, error) {
	var active int
	if err := db.QueryRow(ctx, sqlActiveKindCount, id, kind).Scan(&active); err != nil {
		return 0, err
	}

	return active, nil
}

// trialCapped answers 423 cap_reached when a trial brigade holds its cap of
// the kind already (a cap of 0 closes the kind in trial).
func trialCapped(ctx context.Context, db *pgxpool.Pool, cfg config, kind string, id uuid.UUID, out string) (answer, bool) {
	active, err := activeKind(ctx, db, id, kind)
	if err != nil {
		return answer{Code: 500, Status: statusError, BrigadeID: out, Message: "count keys: " + err.Error()}, true
	}

	extra, max := trialLimit(cfg, kind, active)
	if extra < max {
		return answer{}, false
	}

	return answer{Code: 423, Status: statusCapReached, BrigadeID: out, Kind: kind, Active: active, Max: max,
		Message: fmt.Sprintf("a trial may hold %d extra %s keys, this brigade has %d", max, kind, extra)}, true
}

// paidCapped answers 423 cap_reached when a paid brigade holds PRO_PAID_MAX_*
// keys of the kind already, the included set counted (a cap of 0 closes the
// kind). The same answer as in trial, so the web and the bot show one dialog.
func paidCapped(ctx context.Context, db *pgxpool.Pool, cfg config, kind string, id uuid.UUID, out string) (answer, bool) {
	active, err := activeKind(ctx, db, id, kind)
	if err != nil {
		return answer{Code: 500, Status: statusError, BrigadeID: out, Message: "count keys: " + err.Error()}, true
	}

	max := paidLimit(cfg, kind)
	if active < max {
		return answer{}, false
	}

	return answer{Code: 423, Status: statusCapReached, BrigadeID: out, Kind: kind, Active: active, Max: max,
		Message: fmt.Sprintf("a paid brigade may hold %d %s keys, this brigade has %d", max, kind, active)}, true
}

// rateLimited: PRO_KEY_ISSUES_PER_DAY requests per 24 h and one per
// PRO_KEY_ISSUE_MINUTES, counted on the key_requested journal rows.
func rateLimited(ctx context.Context, db *pgxpool.Pool, cfg config, id uuid.UUID, now time.Time) (time.Time, bool) {
	var (
		n           int
		first, last pgtype.Timestamp
	)

	if err := db.QueryRow(ctx, sqlRequestsSince, id, prokeys.ActionKeyRequested, now.Add(-24*time.Hour)).Scan(&n, &first, &last); err != nil {
		return time.Time{}, false
	}

	if cfg.issuesPerDay > 0 && n >= cfg.issuesPerDay && first.Valid {
		return first.Time.UTC().Add(24 * time.Hour), true
	}

	if cfg.issueEvery > 0 && last.Valid && last.Time.UTC().Add(cfg.issueEvery).After(now) {
		return last.Time.UTC().Add(cfg.issueEvery), true
	}

	return time.Time{}, false
}

// includedSet: the PRO_INCLUDED_KEYS keys (PRO_INCLUDED_KIND) of a new PRO brigade, once.
func includedSet(ctx context.Context, db *pgxpool.Pool, p prokeys.Partner, cfg config, a args, id uuid.UUID, out, state string) answer {
	if state != "trial" && state != "paid" {
		return answer{Code: 409, Status: statusNotPaid, BrigadeID: out, Message: "PRO is not active: " + state}
	}

	rep, err := prokeys.IssueIncludedFor(ctx, db, p, id, a.tg, cfg.includedKind, cfg.included)
	if err != nil {
		answ := partnerFailure(err, out)
		if rep != nil {
			answ.Issued, answ.Had = rep.Issued, rep.Had
		}

		return answ
	}

	n, _ := activeKeys(ctx, db, id)

	answ := answer{Code: 200, Status: statusIncluded, BrigadeID: out, Kind: cfg.includedKind, Issued: rep.Issued, Had: rep.Had, Active: n}
	if rep.Before {
		answ.Message = "included set was issued before"
	}

	return answ
}

func activeKeys(ctx context.Context, db *pgxpool.Pool, id uuid.UUID) (int, error) {
	rows, err := prokeys.List(ctx, db, id)
	if err != nil {
		return 0, err
	}

	n := 0

	for _, r := range rows {
		if r.Active() && r.GoodID != "" {
			n++
		}
	}

	return n, nil
}

func issuedAnswer(out, kind string, res *prokeys.Issued) answer {
	answ := answer{Code: 200, Status: statusIssued, BrigadeID: out, Kind: kind, Stored: res.Stored}

	if res.Key != nil {
		answ.KeyName = res.Key.Name
	}

	if res.Report != nil {
		for _, r := range res.Report.Rows {
			if r.Active() && r.GoodID != "" {
				answ.Active++
			}
		}
	}

	switch {
	case res.SyncErr != "":
		answ.Message = "created; the goods sync failed, the next ckpro run stores it"
	case !res.Stored:
		answ.Message = "created; not in the goods list yet, the next sync stores it"
	}

	return answ
}

// partnerFailure maps the prokeys/partner errors to answers.
func partnerFailure(err error, out string) answer {
	switch {
	case errors.Is(err, prokeys.ErrDuplicateRequest):
		return answer{Code: 409, Status: statusDuplicate, BrigadeID: out, Message: err.Error()}
	case errors.Is(err, prokeys.ErrKeyLimit):
		return answer{Code: 423, Status: statusCapReached, BrigadeID: out, Message: err.Error()}
	case errors.Is(err, partner.ErrNoBillingUser):
		return answer{Code: 422, Status: statusNoBillingUser, BrigadeID: out, Message: err.Error()}
	case errors.Is(err, partner.ErrBillingUserMismatch):
		return answer{Code: 422, Status: statusBillingMismatch, BrigadeID: out, Message: err.Error()}
	case errors.Is(err, partner.ErrNoAdminAPI), errors.Is(err, partner.ErrNoIssueEndpoint), errors.Is(err, partner.ErrBadConfig):
		return answer{Code: 503, Status: statusPartnerOff, BrigadeID: out, Message: err.Error()}
	default:
		return answer{Code: 502, Status: statusPartnerError, BrigadeID: out, Message: err.Error()}
	}
}

// obfuscate maps a brigade id to the partner user id and back (XOR with the masked OBFS_UUID).
func (c config) obfuscate(in uuid.UUID) uuid.UUID {
	var out uuid.UUID

	for i := range 16 {
		out[i] = in[i] ^ c.obfsUUID[i]
	}

	return out
}
