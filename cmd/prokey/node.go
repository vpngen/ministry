package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/vpngen/ministry/internal/partner"
	"github.com/vpngen/ministry/internal/prokeys"
)

// Node mode: a keydesk node asks for an extra key of one of its brigades.
// Identity is the realm bound to the node's SSH key (cmd/sshcmd/prokey_node.sh
// passes it as -realm); the request itself is JSON on stdin and is parsed
// here, never by a shell. PRO_STATE_TRIAL.md 10.

const (
	// the brigade's current realm (patch 006: one featured row per brigade)
	sqlBrigadeRealm = `
SELECT realm_id FROM head.brigadier_realms WHERE brigade_id = $1 AND featured
`
	// extra-key requests of all brigades of a realm since a moment (node limit)
	sqlRealmRequestsSince = `
SELECT count(*), min(a.event_time)
FROM head.brigadier_pro_actions a
JOIN head.brigadier_realms r ON r.brigade_id = a.brigade_id AND r.featured
WHERE r.realm_id = $1 AND a.event_name = $2 AND a.event_time > $3
`

	nodeRequestMaxBytes = 4096
)

// nodeRequest is what the node sends on stdin.
type nodeRequest struct {
	BrigadeID string `json:"brigade_id"`           // the brigade id itself (not obfuscated: the node helper derives it from the brigade's unix user)
	Kind      string `json:"kind,omitempty"`       // basic | unlim (issue)
	RequestID string `json:"request_id,omitempty"` // idempotency id; default: a new uuid
	Action    string `json:"action,omitempty"`     // issue (default) | revoke
	GoodID    string `json:"good_id,omitempty"`    // revoke: the partner good to switch off
}

// Actions a node may ask for (decision 39: the brigadier's own switch-off).
const (
	actionIssue  = "issue"
	actionRevoke = "revoke"
)

// goodIDRe: a partner good id as the node names it.
var goodIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,60}$`)

// requestIDRe: what a request id may look like (it ends up in the journal and in the partner's request id).
var requestIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// readNodeRequest fills bid, kind and request of a from the JSON on r, at
// most nodeRequestMaxBytes, unknown fields refused.
func readNodeRequest(r io.Reader, a *args) error {
	dec := json.NewDecoder(io.LimitReader(r, nodeRequestMaxBytes))
	dec.DisallowUnknownFields()

	var req nodeRequest
	if err := dec.Decode(&req); err != nil {
		return fmt.Errorf("request json: %w", err)
	}

	id, err := uuid.Parse(strings.TrimSpace(req.BrigadeID))
	if err != nil || id == uuid.Nil {
		return fmt.Errorf("brigade_id: %w", errInvalidArgs)
	}

	action := strings.ToLower(strings.TrimSpace(req.Action))

	kind := strings.ToLower(strings.TrimSpace(req.Kind))

	switch action {
	case "", actionIssue:
		action = actionIssue

		if kind != partner.KindBasic && kind != partner.KindUnlim {
			return fmt.Errorf("kind %q: %w", req.Kind, errInvalidArgs)
		}
	case actionRevoke:
		// decision 39: the brigadier switches one of the brigade's keys off
		// from the keydesk; the good id names it, the kind is not needed
		good := strings.TrimSpace(req.GoodID)
		if good == "" || !goodIDRe.MatchString(good) {
			return fmt.Errorf("good_id: %w", errInvalidArgs)
		}

		a.goodID = good
	default:
		return fmt.Errorf("action %q: %w", req.Action, errInvalidArgs)
	}

	a.action = action

	request := strings.TrimSpace(req.RequestID)

	switch {
	case request == "":
		request = uuid.New().String()
	case !requestIDRe.MatchString(request):
		return fmt.Errorf("request_id: %w", errInvalidArgs)
	}

	a.bid, a.kind, a.request = id, kind, request

	return nil
}

// resolveNodeBrigade: the brigade the node names must live in the realm of
// the node's key. Anything else is refused before the PRO state is even read.
func resolveNodeBrigade(ctx context.Context, db *pgxpool.Pool, cfg config, a args) (uuid.UUID, answer) {
	id := a.bid // node mode carries the brigade id itself, see nodeRequest

	var realm uuid.UUID

	switch err := db.QueryRow(ctx, sqlBrigadeRealm, id).Scan(&realm); {
	case errors.Is(err, pgx.ErrNoRows):
		return uuid.Nil, answer{Code: 404, Status: statusNotFound, BrigadeID: cfg.obfuscate(id).String(), Message: "no such brigade"}
	case err != nil:
		return uuid.Nil, answer{Code: 500, Status: statusError, BrigadeID: cfg.obfuscate(id).String(), Message: "brigade realm: " + err.Error()}
	}

	if realm != a.realm {
		return uuid.Nil, answer{Code: 403, Status: statusNotOwner, BrigadeID: cfg.obfuscate(id).String(), Message: "the brigade is not on this node"}
	}

	return id, answer{}
}

// realmLimited: PRO_KEY_REALM_PER_HOUR extra-key requests per node per hour,
// all its brigades together; bounds what a stolen node key can do.
func realmLimited(ctx context.Context, db *pgxpool.Pool, cfg config, realm uuid.UUID, now time.Time) (time.Time, bool) {
	if cfg.realmPerHour <= 0 {
		return time.Time{}, false
	}

	var (
		n     int
		first pgtype.Timestamp
	)

	if err := db.QueryRow(ctx, sqlRealmRequestsSince, realm, prokeys.ActionKeyRequested, now.Add(-time.Hour)).Scan(&n, &first); err != nil {
		return time.Time{}, false
	}

	if n >= cfg.realmPerHour && first.Valid {
		return first.Time.UTC().Add(time.Hour), true
	}

	return time.Time{}, false
}

// requestInfo is the journal text of a key request; the node path names the node.
func requestInfo(a args) string {
	if a.node {
		return fmt.Sprintf("extra %s key requested from node %s (request %s)", a.kind, a.realm, a.request)
	}

	return fmt.Sprintf("extra %s key requested (request %s)", a.kind, a.request)
}
