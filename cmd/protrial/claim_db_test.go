package main

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/vpngen/ministry/internal/procards"
)

// The DB tests run against a database with the ministry schema (sql/init +
// sql/patch up to 027), e.g. the scratch cluster used while developing:
//
//	TEST_DB_URL=postgres://postgres@127.0.0.1:54329/vgdept go test ./cmd/protrial
//
// Without TEST_DB_URL they are skipped.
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

// newBrigade creates a provisioned brigade (brigadiers_ids, brigadiers,
// brigadier_realms featured) on the fixture realm.
func (f *fixture) newBrigade(t *testing.T, db *pgxpool.Pool, name string) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	id := uuid.New()

	for _, q := range []struct {
		sql  string
		args []any
	}{
		{"INSERT INTO head.brigadiers_ids (brigade_id, created_at) VALUES ($1, NOW() AT TIME ZONE 'UTC')", []any{id}},
		{"INSERT INTO head.brigadiers (brigade_id, brigadier, person) VALUES ($1, $2, '{}'::json)", []any{id, name + " " + id.String()[:8]}},
		{"INSERT INTO head.brigadier_realms (brigade_id, realm_id, draft, featured) VALUES ($1, $2, false, true)", []any{id, f.realm}},
	} {
		if _, err := db.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("fixture %s: %s", q.sql[:40], err)
		}
	}

	f.brigades = append(f.brigades, id)

	return id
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
				"push_messages", "pro_cards", "pro_telegram_ids", "free_telegram_ids", "brigadier_vip", "brigadier_realms", "brigadiers", "brigadiers_ids"} {
				db.Exec(ctx, "DELETE FROM head."+tbl+" WHERE brigade_id = $1", id)
			}
		}

		db.Exec(ctx, "DELETE FROM head.realms WHERE realm_id = $1", f.realm)
	})

	return f
}

func TestClaimDB(t *testing.T) {
	db := testDB(t)
	f := newFixture(t, db)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	const tgid = 24537000000001

	regular := f.newBrigade(t, db, "Regular")

	d, err := claim(ctx, db, regular, tgid, "ru", now, 14, 0)
	if err != nil || d.Code != 200 || d.Status != statusTrial {
		t.Fatalf("first claim: %+v, %v", d, err)
	}

	var (
		state     string
		finalizer bool
		claims    int
		linked    int64
	)

	if err := db.QueryRow(ctx, "SELECT state, finalizer FROM head.brigadier_pro WHERE brigade_id = $1", regular).Scan(&state, &finalizer); err != nil {
		t.Fatalf("pro row: %s", err)
	}
	if state != stateTrial || finalizer {
		t.Fatalf("pro row = %s/%v, want trial/false", state, finalizer)
	}
	if err := db.QueryRow(ctx, "SELECT count(*) FROM head.pro_trial_claims WHERE brigade_id = $1 AND telegram_id = $2 AND ended_at IS NULL", regular, tgid).Scan(&claims); err != nil || claims != 1 {
		t.Fatalf("claims = %d, %v", claims, err)
	}
	if err := db.QueryRow(ctx, "SELECT telegram_id FROM head.pro_telegram_ids WHERE brigade_id = $1", regular).Scan(&linked); err != nil || linked != tgid {
		t.Fatalf("pro_telegram_ids = %d, %v", linked, err)
	}
	var inFree int
	if err := db.QueryRow(ctx, "SELECT count(*) FROM head.free_telegram_ids WHERE brigade_id = $1", regular).Scan(&inFree); err != nil || inFree != 0 {
		t.Fatalf("protrial must not touch free_telegram_ids: %d, %v", inFree, err)
	}

	var guide int
	if err := db.QueryRow(ctx, "SELECT count(*) FROM head.push_messages WHERE brigade_id = $1 AND event_type = $2", regular, eventGuide).Scan(&guide); err != nil || guide != 1 {
		t.Fatalf("guide push after the trial claim = %d, %v", guide, err)
	}

	// Same brigade again: already active.
	if d, err := claim(ctx, db, regular, tgid, "ru", now.Add(time.Hour), 14, 0); err != nil || d.Code != 409 {
		t.Fatalf("second claim: %+v, %v", d, err)
	}

	// Another brigade of the same chat while the trial runs: refused.
	second := f.newBrigade(t, db, "Second")
	if d, err := claim(ctx, db, second, tgid, "ru", now.Add(time.Hour), 14, 0); err != nil || d.Code != 429 {
		t.Fatalf("other trial active: %+v, %v", d, err)
	}

	// A different chat may take a trial on that brigade.
	if d, err := claim(ctx, db, second, tgid+1, "en", now.Add(time.Hour), 7, 0); err != nil || d.Code != 200 || d.Days != 7 {
		t.Fatalf("second brigade, other chat: %+v, %v", d, err)
	}

	// After the trial ended the free period stays used.
	if _, err := db.Exec(ctx, "UPDATE head.brigadier_pro SET state = 'expired' WHERE brigade_id = $1", regular); err != nil {
		t.Fatal(err)
	}
	if d, err := claim(ctx, db, regular, tgid, "ru", now.Add(20*24*time.Hour), 14, 0); err != nil || d.Code != 422 {
		t.Fatalf("trial used: %+v, %v", d, err)
	}

	// VIP brigade: paid month at once, no claim row, the card goes out with it.
	batch := "test-" + uuid.NewString()[:8]
	cardLink := "https://t.me/cards?start=" + batch
	t.Cleanup(func() { db.Exec(ctx, "DELETE FROM head.pro_cards WHERE batch = $1", batch) })
	if _, err := procards.Import(ctx, db, []procards.ImportRow{{Link: cardLink}}, procards.PoolPro, batch); err != nil {
		t.Fatalf("card pool: %v", err)
	}

	vip := f.newBrigade(t, db, "Vip")
	if _, err := db.Exec(ctx, "INSERT INTO head.brigadier_vip (brigade_id, vip_expire, finalizer) VALUES ($1, $2, true)", vip, now.Add(30*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	d, err = claim(ctx, db, vip, tgid+2, "ru", now, 14, 0)
	if err != nil || d.Code != 200 || d.Status != statusPaid || !d.VIP {
		t.Fatalf("vip claim: %+v, %v", d, err)
	}
	if err := db.QueryRow(ctx, "SELECT count(*) FROM head.pro_trial_claims WHERE brigade_id = $1", vip).Scan(&claims); err != nil || claims != 0 {
		t.Fatalf("vip claims = %d, want 0", claims)
	}
	if err := db.QueryRow(ctx, "SELECT count(*) FROM head.push_messages WHERE brigade_id = $1 AND event_type = $2", vip, eventGuide).Scan(&guide); err != nil || guide != 1 {
		t.Fatalf("guide push after the vip claim = %d, %v", guide, err)
	}

	var (
		cardURL     string
		trialUsedAt *time.Time
	)
	if err := db.QueryRow(ctx, "SELECT vars->>'card_url' FROM head.push_messages WHERE brigade_id = $1 AND event_type = $2", vip, procards.EventCard).Scan(&cardURL); err != nil || cardURL != cardLink {
		t.Fatalf("card push after the vip claim = %q, %v", cardURL, err)
	}
	if card, ok, err := procards.ForBrigade(ctx, db, vip); err != nil || !ok || card.TelegramID.Int64 != tgid+2 {
		t.Fatalf("card row: %+v %v %v", card, ok, err)
	}
	if err := db.QueryRow(ctx, "SELECT trial_used_at FROM head.brigadier_pro WHERE brigade_id = $1", vip).Scan(&trialUsedAt); err != nil || trialUsedAt != nil {
		t.Fatalf("vip upgrade must not spend the free period: %v, %v", trialUsedAt, err)
	}

	// A second VIP brigade of a chat that has a card: PRO yes, card no, pool untouched.
	vip2 := f.newBrigade(t, db, "Vip2")
	if _, err := db.Exec(ctx, "INSERT INTO head.brigadier_vip (brigade_id, vip_expire, finalizer) VALUES ($1, $2, true)", vip2, now.Add(30*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if d, err := claim(ctx, db, vip2, tgid+2, "ru", now, 14, 0); err != nil || d.Code != 200 || d.Status != statusPaid {
		t.Fatalf("vip2 claim: %+v, %v", d, err)
	}
	if _, ok, _ := procards.ForBrigade(ctx, db, vip2); ok {
		t.Fatal("second brigade of the same chat got a card")
	}

	// A brigade without a realm is refused before anything is written.
	orphan := uuid.New()
	if _, err := db.Exec(ctx, "INSERT INTO head.brigadiers_ids (brigade_id, created_at) VALUES ($1, NOW() AT TIME ZONE 'UTC')", orphan); err != nil {
		t.Fatal(err)
	}
	f.brigades = append(f.brigades, orphan)
	if _, err := claim(ctx, db, orphan, tgid+3, "ru", now, 14, 0); err == nil || err != errNotProvisioned {
		t.Fatalf("orphan: err = %v, want errNotProvisioned", err)
	}
}
