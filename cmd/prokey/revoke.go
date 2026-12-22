package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/vpngen/ministry/internal/prokeys"
)

// sqlKeyByGood - the brigade's stored key for a partner good id (the newest
// row when the same good was listed twice).
const sqlKeyByGood = `
SELECT key_id, kind, revoked_at IS NOT NULL
FROM head.brigadier_pro_keys
WHERE brigade_id = $1 AND good_id = $2
ORDER BY key_id DESC
LIMIT 1
`

// revokeKey - the brigadier's own switch-off of one key from the keydesk
// (decision 39, 2026-12-22): the good is revoked at the partner and the row
// marked, so the ledger bills the key up to today and no further. Allowed in
// every PRO state (an ended PRO loses its keys anyway); no rate limit, a
// switch-off costs nothing at the partner. Asking twice answers 200 again.
func revokeKey(ctx context.Context, db *pgxpool.Pool, p prokeys.Partner, a args, id uuid.UUID, out string) answer {
	var (
		keyID   int64
		kind    string
		revoked bool
	)

	switch err := db.QueryRow(ctx, sqlKeyByGood, id, a.goodID).Scan(&keyID, &kind, &revoked); {
	case errors.Is(err, pgx.ErrNoRows):
		return answer{Code: 404, Status: statusNotFound, BrigadeID: out, Message: "no such key of this brigade"}
	case err != nil:
		return answer{Code: 500, Status: statusError, BrigadeID: out, Message: "key lookup: " + err.Error()}
	}

	if revoked {
		return answer{Code: 200, Status: statusRevoked, BrigadeID: out, Kind: kind, Message: "key was revoked already"}
	}

	reason := fmt.Sprintf("brigadier from the keydesk, request %s", a.request)

	if _, err := prokeys.RevokeKey(ctx, db, p, keyID, reason, false); err != nil {
		if errors.Is(err, prokeys.ErrNotFound) {
			return answer{Code: 200, Status: statusRevoked, BrigadeID: out, Kind: kind, Message: "key was revoked already"}
		}

		return partnerFailure(err, out)
	}

	return answer{Code: 200, Status: statusRevoked, BrigadeID: out, Kind: kind, Message: "key revoked at the partner"}
}
