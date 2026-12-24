package main

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Runs against a database with the ministry schema up to patch 027:
//
//	TEST_DB_URL=postgres://postgres@127.0.0.1:54329/vgdept go test ./cmd/ckpro
func testDB(t *testing.T) *pgxpool.Pool {
	t.Helper()

	url := os.Getenv("TEST_DB_URL")
	if url == "" {
		t.Skip("TEST_DB_URL not set")
	}

	db, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatalf("connect: %s", err)
	}

	t.Cleanup(db.Close)

	return db
}

type fixture struct {
	realm    uuid.UUID
	brigades []uuid.UUID
}

func newFixture(t *testing.T, db *pgxpool.Pool) *fixture {
	t.Helper()
	ctx := context.Background()
	f := &fixture{realm: uuid.New()}

	if _, err := db.Exec(ctx, "INSERT INTO head.realms (realm_id, realm_name, control_ip, is_active, open_for_regs) VALUES ($1, $2, '192.0.2.1', true, true)",
		f.realm, "test-"+f.realm.String()[:8]); err != nil {
		t.Fatalf("fixture realm: %s", err)
	}

	t.Cleanup(func() {
		for _, id := range f.brigades {
			for _, tbl := range []string{"pro_trial_claims", "brigadier_pro_actions", "brigadier_pro_keys", "brigadier_pro",
				"push_messages", "pro_cards", "free_telegram_ids", "brigadier_realms", "brigadiers", "brigadiers_ids"} {
				db.Exec(ctx, "DELETE FROM head."+tbl+" WHERE brigade_id = $1", id)
			}
		}

		db.Exec(ctx, "DELETE FROM head.realms WHERE realm_id = $1", f.realm)
	})

	return f
}

// proBrigade creates a provisioned brigade with the given PRO row.
func (f *fixture) proBrigade(t *testing.T, db *pgxpool.Pool, state string, trialUntil, paidUntil *time.Time) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	id := uuid.New()

	for _, q := range []struct {
		sql  string
		args []any
	}{
		{"INSERT INTO head.brigadiers_ids (brigade_id, created_at) VALUES ($1, NOW() AT TIME ZONE 'UTC')", []any{id}},
		{"INSERT INTO head.brigadiers (brigade_id, brigadier, person) VALUES ($1, $2, '{}'::json)", []any{id, "Pro " + id.String()[:8]}},
		{"INSERT INTO head.brigadier_realms (brigade_id, realm_id, draft, featured) VALUES ($1, $2, false, true)", []any{id, f.realm}},
		{"INSERT INTO head.brigadier_pro (brigade_id, state, trial_until, paid_until, trial_used_at, finalizer) VALUES ($1, $2, $3, $4, NOW() AT TIME ZONE 'UTC', true)",
			[]any{id, state, trialUntil, paidUntil}},
		{"INSERT INTO head.pro_trial_claims (telegram_id, brigade_id, until) VALUES (1, $1, COALESCE($2, NOW() AT TIME ZONE 'UTC'))", []any{id, trialUntil}},
	} {
		if _, err := db.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("fixture %s: %s", q.sql[:40], err)
		}
	}

	f.brigades = append(f.brigades, id)

	return id
}

func pushes(t *testing.T, db *pgxpool.Pool, id uuid.UUID) []string {
	t.Helper()

	rows, err := db.Query(context.Background(), "SELECT event_type FROM head.push_messages WHERE brigade_id = $1 ORDER BY event_type", id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	var out []string

	for rows.Next() {
		var e string
		if err := rows.Scan(&e); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}

	return out
}

func proRow(t *testing.T, db *pgxpool.Pool, id uuid.UUID) (string, bool) {
	t.Helper()

	var (
		state     string
		finalizer bool
	)

	if err := db.QueryRow(context.Background(), "SELECT state, finalizer FROM head.brigadier_pro WHERE brigade_id = $1", id).Scan(&state, &finalizer); err != nil {
		t.Fatal(err)
	}

	return state, finalizer
}

func TestCkproDB(t *testing.T) {
	db := testDB(t)
	f := newFixture(t, db)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	day := 24 * time.Hour
	at := func(d time.Duration) *time.Time { x := now.Add(d); return &x }

	endedTrial := f.proBrigade(t, db, "trial", at(-time.Hour), nil)
	runningTrial := f.proBrigade(t, db, "trial", at(day+12*time.Hour), nil) // 2d reminder due, 1d not yet
	lastDay := f.proBrigade(t, db, "trial", at(12*time.Hour), nil)          // both reminders due
	overdue := f.proBrigade(t, db, "paid", nil, at(-8*day))                 // beyond the 7-day grace
	inGrace := f.proBrigade(t, db, "paid", nil, at(-2*day))                 // still inside grace
	paidSoon := f.proBrigade(t, db, "paid", nil, at(day))                   // paid_3d due
	dripDay5 := f.proBrigade(t, db, "trial", at(9*day), nil)                // started 5 days ago: day5 tip due, day1 and day3 too late
	setTrialStart(t, db, dripDay5, now.Add(-5*day-time.Hour))
	dripEarly := f.proBrigade(t, db, "trial", at(13*day+time.Hour), nil) // started 23 hours ago: nothing due yet
	setTrialStart(t, db, dripEarly, now.Add(-23*time.Hour))

	if err := expireTrials(ctx, db, now, true); err != nil {
		t.Fatal(err)
	}
	if err := expirePaid(ctx, db, now, 7, true); err != nil {
		t.Fatal(err)
	}
	if err := queueReminders(ctx, db, now, true); err != nil {
		t.Fatal(err)
	}

	if s, fin := proRow(t, db, endedTrial); s != "expired" || fin {
		t.Fatalf("ended trial = %s/%v, want expired/false", s, fin)
	}
	if got := pushes(t, db, endedTrial); len(got) != 1 || got[0] != EventTrialEnded {
		t.Fatalf("ended trial pushes = %v", got)
	}
	var open int
	if err := db.QueryRow(ctx, "SELECT count(*) FROM head.pro_trial_claims WHERE brigade_id = $1 AND ended_at IS NULL", endedTrial).Scan(&open); err != nil || open != 0 {
		t.Fatalf("open claims after trial end = %d, %v", open, err)
	}

	if s, _ := proRow(t, db, runningTrial); s != "trial" {
		t.Fatalf("running trial = %s", s)
	}
	if got := pushes(t, db, runningTrial); len(got) != 1 || got[0] != EventTrial2d {
		t.Fatalf("running trial pushes = %v, want only trial_2d", got)
	}
	if got := pushes(t, db, lastDay); len(got) != 2 || got[0] != EventTrial1d || got[1] != EventTrial2d {
		t.Fatalf("last day pushes = %v, want trial_1d + trial_2d", got)
	}
	if got := pushes(t, db, dripDay5); len(got) != 1 || got[0] != EventTrialDay5 {
		t.Fatalf("drip pushes = %v, want only trial_day5", got)
	}
	if got := pushes(t, db, dripEarly); len(got) != 0 {
		t.Fatalf("early trial pushes = %v, want none", got)
	}

	if s, fin := proRow(t, db, overdue); s != "expired" || fin {
		t.Fatalf("overdue paid = %s/%v, want expired/false", s, fin)
	}
	if got := pushes(t, db, overdue); len(got) != 1 || got[0] != EventExpired {
		t.Fatalf("overdue pushes = %v", got)
	}
	if s, _ := proRow(t, db, inGrace); s != "paid" {
		t.Fatalf("in grace = %s, want paid", s)
	}
	if got := pushes(t, db, paidSoon); len(got) != 1 || got[0] != EventPaid3d {
		t.Fatalf("paid soon pushes = %v", got)
	}

	// Reminders are queued once: a second run adds nothing.
	if err := queueReminders(ctx, db, now.Add(time.Minute), true); err != nil {
		t.Fatal(err)
	}
	if got := pushes(t, db, lastDay); len(got) != 2 {
		t.Fatalf("second run duplicated reminders: %v", got)
	}

	// MOCK apply: pending rows get finalizer and a 'node' action with the relayed command.
	if err := applyToNodes(ctx, db, nil, true, true); err != nil {
		t.Fatal(err)
	}
	for _, id := range []uuid.UUID{endedTrial, overdue} {
		if _, fin := proRow(t, db, id); !fin {
			t.Fatalf("%s not finalized after apply", id)
		}
		var cmd string
		if err := db.QueryRow(ctx, "SELECT event_info FROM head.brigadier_pro_actions WHERE brigade_id = $1 AND event_name = 'node'", id).Scan(&cmd); err != nil {
			t.Fatalf("node action for %s: %s", id, err)
		}
		if cmd[:6] != "prooff" {
			t.Fatalf("node command for expired row = %q", cmd)
		}
	}
}

func TestNodeCommand(t *testing.T) {
	id := uuid.MustParse("ec3de688-f76b-4ffd-9ffc-095a75264d01")
	until := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)

	p := pending{BrigadeID: id, State: "trial"}
	p.TrialUntil.Time, p.TrialUntil.Valid = until, true
	if got, want := p.nodeCommand(), "proon -id 5Q66NCHXNNH73H74BFNHKJSNAE -state trial -until 2026-12-23T10:00:00Z"; got != want {
		t.Fatalf("trial: %q, want %q", got, want)
	}

	p = pending{BrigadeID: id, State: "paid"} // open-ended manual proon
	if got, want := p.nodeCommand(), "proon -id 5Q66NCHXNNH73H74BFNHKJSNAE -state paid"; got != want {
		t.Fatalf("paid open-ended: %q, want %q", got, want)
	}

	// a brigade bound to another billing user: the node is told which one
	p = pending{BrigadeID: id, State: "paid"}
	p.BillingUser.Bytes, p.BillingUser.Valid = uuid.MustParse("994c1e8f-cce6-4a4d-b28c-57943b8822ec"), true
	if got, want := p.nodeCommand(), "proon -id 5Q66NCHXNNH73H74BFNHKJSNAE -state paid -user 994c1e8f-cce6-4a4d-b28c-57943b8822ec"; got != want {
		t.Fatalf("bound: %q, want %q", got, want)
	}

	p = pending{BrigadeID: id, State: "cancelled"}
	if got, want := p.nodeCommand(), "prooff -id 5Q66NCHXNNH73H74BFNHKJSNAE -state cancelled"; got != want {
		t.Fatalf("cancelled: %q, want %q", got, want)
	}
}

// setTrialStart moves the trial start (trial_used_at) of a fixture brigade.
func setTrialStart(t *testing.T, db *pgxpool.Pool, id uuid.UUID, start time.Time) {
	t.Helper()

	if _, err := db.Exec(context.Background(), "UPDATE head.brigadier_pro SET trial_used_at = $2 WHERE brigade_id = $1", id, start); err != nil {
		t.Fatal(err)
	}
}
