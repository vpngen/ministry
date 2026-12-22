package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/vpngen/ministry/internal/partner"
	"github.com/vpngen/ministry/internal/prokeys"
)

// Socket keys (step 5, PRO_STATE_TRIAL.md 7): with the partner configured
// (PRO_PRODUCT_* set) every run
//   - pulls the goods list of PRO brigades whose last pull is older than
//     PRO_KEYS_SYNC_MINUTES (at most PRO_PARTNER_MAX_CALLS brigades per run),
//     so a key added at the partner (by hand or by issue) lands in
//     head.brigadier_pro_keys within that window;
//   - revokes, one good at a time, the keys of brigades whose PRO ended
//     (state expired or cancelled) PRO_KEYS_REVOKE_DELAY_DAYS ago, the days
//     the brigadier has to pay; leftovers are retried next run;
//   - with PRO_ISSUE_URL set, issues the included set once per brigade when it
//     enters trial or paid (all Basic), journal event keys_included.
//
// Partner failures are logged and never stop the run; database errors do.
// Abuse note: all calls go to the partner hosts ckvip polls every minute, a
// handful per run, never more than the cap.

const (
	ActionKeysIncluded = prokeys.ActionKeysIncluded

	sqlBrigadesToSync = `
SELECT bp.brigade_id
FROM head.brigadier_pro bp
LEFT JOIN head.deleted_brigadiers d ON d.brigade_id = bp.brigade_id
LEFT JOIN head.brigadier_pro_keys_sync s ON s.brigade_id = bp.brigade_id
WHERE d.brigade_id IS NULL
  AND bp.state IN ('trial', 'paid')
  AND (s.synced_at IS NULL OR s.synced_at < $1)
ORDER BY s.synced_at NULLS FIRST, bp.brigade_id
LIMIT $2
`
	// Ended brigades whose keys are still active, once the revoke delay since
	// the end has passed. The end is the last 'end' (ckpro) or 'cancel'
	// (proctl prooff) journal row; a row set by hand without one falls back
	// to the state's update_time. A brigade that pays within the delay is
	// 'paid' again and drops out of this list, keys untouched. A trial that
	// ended unpaid gets no delay (decision 39, the pushes promise the keys
	// are off the day after): $3 is now, $2 is now minus the delay.
	sqlBrigadesToRevoke = `
SELECT DISTINCT k.brigade_id, bp.state
FROM head.brigadier_pro_keys k
JOIN head.brigadier_pro bp ON bp.brigade_id = k.brigade_id
WHERE k.revoked_at IS NULL AND k.good_id <> ''
  AND bp.state IN ('expired', 'cancelled')
  AND COALESCE(
        (SELECT max(a.event_time) FROM head.brigadier_pro_actions a
         WHERE a.brigade_id = bp.brigade_id AND a.event_name IN ('end', 'cancel')),
        bp.update_time) <= CASE WHEN bp.reason = 'trial ended' THEN $3::timestamp ELSE $2::timestamp END
ORDER BY k.brigade_id
LIMIT $1
`
	// Active brigades whose included set was not issued in the current PRO
	// period: no keys_included row newer than the last 'end' / 'cancel'. A
	// trial that ended unpaid loses its keys; when it pays later, the set is
	// issued again (IssueIncludedForBrigade only adds what is missing).
	sqlBrigadesToIssue = `
SELECT bp.brigade_id
FROM head.brigadier_pro bp
LEFT JOIN head.deleted_brigadiers d ON d.brigade_id = bp.brigade_id
WHERE d.brigade_id IS NULL
  AND bp.state IN ('trial', 'paid')
  AND NOT EXISTS (
        SELECT 1 FROM head.brigadier_pro_actions a
        WHERE a.brigade_id = bp.brigade_id AND a.event_name = $1
          AND a.event_time >= COALESCE(
                (SELECT max(e.event_time) FROM head.brigadier_pro_actions e
                 WHERE e.brigade_id = bp.brigade_id AND e.event_name IN ('end', 'cancel')),
                '-infinity'::timestamp))
ORDER BY bp.update_time
LIMIT $2
`
	sqlActiveKeyCount = `
SELECT count(*) FROM head.brigadier_pro_keys WHERE brigade_id = $1 AND good_id <> '' AND revoked_at IS NULL
`
	sqlAddNamedAction = `
INSERT INTO head.brigadier_pro_actions (brigade_id, event_time, event_name, event_info)
VALUES ($1, clock_timestamp() AT TIME ZONE 'UTC', $2, $3)
`
)

// syncKeys pulls the goods of the PRO brigades due for a pull.
func syncKeys(ctx context.Context, db *pgxpool.Pool, p prokeys.Partner, now time.Time, every time.Duration, maxCalls int, silent bool) error {
	rows, err := db.Query(ctx, sqlBrigadesToSync, now.Add(-every), maxCalls)
	if err != nil {
		return fmt.Errorf("brigades to sync: %w", err)
	}

	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return fmt.Errorf("brigades to sync: %w", err)
	}

	for _, id := range ids {
		rep, err := prokeys.Sync(ctx, db, p, id)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: keys sync %s: %s\n", LogTag, id, err)

			continue
		}

		if !silent && (rep.Added > 0 || rep.Gone > 0 || len(rep.Undecodable) > 0) {
			fmt.Fprintf(os.Stderr, "%s: keys sync %s: +%d new, %d gone, %d not decoded\n", LogTag, id, rep.Added, rep.Gone, len(rep.Undecodable))
		}
	}

	return nil
}

// revokeEndedKeys revokes the partner keys of brigades whose PRO ended at
// least delay ago (PRO_KEYS_REVOKE_DELAY_DAYS: the days a brigadier has to
// pay before the keys go).
func revokeEndedKeys(ctx context.Context, db *pgxpool.Pool, p prokeys.Partner, now time.Time, delay time.Duration, maxCalls int, silent bool) error {
	if p.Config().RevokeURL == "" {
		if !silent {
			fmt.Fprintf(os.Stderr, "%s: PRO_REVOKE_URL unset, keys of ended brigades are not revoked\n", LogTag)
		}

		return nil
	}

	rows, err := db.Query(ctx, sqlBrigadesToRevoke, maxCalls, now.Add(-delay), now)
	if err != nil {
		return fmt.Errorf("brigades to revoke: %w", err)
	}

	type bs struct {
		id    uuid.UUID
		state string
	}

	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (bs, error) {
		var b bs

		return b, r.Scan(&b.id, &b.state)
	})
	if err != nil {
		return fmt.Errorf("brigades to revoke: %w", err)
	}

	for _, b := range list {
		n, err := prokeys.RevokeAll(ctx, db, p, b.id, "PRO "+b.state)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: revoke keys of %s (%s): %d done, %s\n", LogTag, b.id, b.state, n, err)

			continue
		}

		if !silent {
			fmt.Fprintf(os.Stderr, "%s: revoked %d keys of %s (%s)\n", LogTag, n, b.id, b.state)
		}
	}

	return nil
}

// issueIncludedKeys gives every new PRO brigade its included keys once: a
// brigade that became paid from the billing feed without a claim through the
// bot gets its set here. With the billing admin API the billing user is found
// by the brigade's user id (prokeys.IssueIncludedForBrigade, 2026-12-21); with
// a partner_api issue (PRO_ISSUE_URL) the old per-key loop runs.
func issueIncludedKeys(ctx context.Context, db *pgxpool.Pool, p prokeys.Partner, included int, kind string, maxCalls int, silent bool) error {
	style := p.Config().IssueStyle()
	if (style != partner.IssueStyleAPI && style != partner.IssueStyleAdmin) || included <= 0 {
		return nil
	}

	if kind == "" {
		kind = partner.KindUnlim
	}

	rows, err := db.Query(ctx, sqlBrigadesToIssue, ActionKeysIncluded, maxCalls)
	if err != nil {
		return fmt.Errorf("brigades to issue: %w", err)
	}

	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return fmt.Errorf("brigades to issue: %w", err)
	}

	for _, id := range ids {
		if style == partner.IssueStyleAdmin {
			rep, err := prokeys.IssueIncludedForBrigade(ctx, db, p, id, kind, included)
			if err != nil {
				fmt.Fprintf(os.Stderr, "%s: included set for %s: %s\n", LogTag, id, err)

				continue
			}

			if rep.Issued > 0 || !silent {
				fmt.Fprintf(os.Stderr, "%s: included set for %s: %d issued, %d already there\n", LogTag, id, rep.Issued, rep.Had)
			}

			continue
		}

		// what the partner already has for the brigade counts (a VIP brigade may hold keys)
		if _, err := prokeys.Sync(ctx, db, p, id); err != nil {
			fmt.Fprintf(os.Stderr, "%s: keys sync before issue %s: %s\n", LogTag, id, err)

			continue
		}

		var have int
		if err := db.QueryRow(ctx, sqlActiveKeyCount, id).Scan(&have); err != nil {
			return fmt.Errorf("count keys of %s: %w", id, err)
		}

		issued := 0

		for i := have; i < included; i++ {
			reqID := fmt.Sprintf("%s-included-%d", id, i)

			if _, err := prokeys.IssueKey(ctx, db, p, id, kind, reqID); err != nil {
				fmt.Fprintf(os.Stderr, "%s: issue included key %d for %s: %s\n", LogTag, i+1, id, err)

				break
			}

			issued++
		}

		if have+issued < included {
			continue // retried next run; the request ids keep a retry from issuing twice
		}

		if _, err := db.Exec(ctx, sqlAddNamedAction, id, ActionKeysIncluded,
			fmt.Sprintf("included set complete: %d issued, %d already there", issued, have)); err != nil {
			return fmt.Errorf("add action: %w", err)
		}

		if !silent {
			fmt.Fprintf(os.Stderr, "%s: included keys of %s: %d issued, %d already there\n", LogTag, id, issued, have)
		}
	}

	return nil
}
