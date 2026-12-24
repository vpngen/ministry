package probill

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/vpngen/ministry/internal/partner"
)

// TEST_DB_URL=postgres://postgres@127.0.0.1:54329/vgdept go test ./internal/probill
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

// brigade: a registered brigade, optionally with a PRO row and chat rows.
func brigade(t *testing.T, db *pgxpool.Pool, state string, paidUntil *time.Time, proChat, vipChat int64) uuid.UUID {
	t.Helper()

	ctx := context.Background()
	id := uuid.New()

	if _, err := db.Exec(ctx, "INSERT INTO head.brigadiers_ids (brigade_id, created_at) VALUES ($1, NOW() AT TIME ZONE 'UTC')", id); err != nil {
		t.Fatalf("fixture: %s", err)
	}

	if state != "" {
		if _, err := db.Exec(ctx, "INSERT INTO head.brigadier_pro (brigade_id, state, trial_until, paid_until, finalizer) VALUES ($1, $2, NULL, $3, true)", id, state, paidUntil); err != nil {
			t.Fatalf("fixture pro: %s", err)
		}
	}

	if proChat != 0 {
		if _, err := db.Exec(ctx, "INSERT INTO head.pro_telegram_ids (brigade_id, telegram_id, lang) VALUES ($1, $2, 'ru')", id, proChat); err != nil {
			t.Fatalf("fixture pro chat: %s", err)
		}
	}

	if vipChat != 0 {
		if _, err := db.Exec(ctx, "INSERT INTO head.vip_telegram_ids (brigade_id, telegram_id) VALUES ($1, $2)", id, vipChat); err != nil {
			t.Fatalf("fixture vip chat: %s", err)
		}
	}

	t.Cleanup(func() {
		for _, tbl := range []string{"push_messages", "brigadier_pro_actions", "pro_trial_claims", "pro_telegram_ids", "vip_telegram_ids", "brigadier_pro", "brigadiers_ids"} {
			db.Exec(ctx, "DELETE FROM head."+tbl+" WHERE brigade_id = $1", id)
		}
	})

	return id
}

func proRow(t *testing.T, db *pgxpool.Pool, id uuid.UUID) (string, *time.Time, bool) {
	t.Helper()

	var (
		state     string
		until     *time.Time
		finalizer bool
	)

	if err := db.QueryRow(context.Background(), "SELECT state, paid_until, finalizer FROM head.brigadier_pro WHERE brigade_id = $1", id).Scan(&state, &until, &finalizer); err != nil {
		t.Fatalf("pro row of %s: %s", id, err)
	}

	return state, until, finalizer
}

func pushes(t *testing.T, db *pgxpool.Pool, id uuid.UUID) int {
	t.Helper()

	var n int
	if err := db.QueryRow(context.Background(), "SELECT count(*) FROM head.push_messages WHERE brigade_id = $1 AND event_type = $2", id, EventPaidStarted).Scan(&n); err != nil {
		t.Fatal(err)
	}

	return n
}

func TestApply(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC)
	month := now.Add(30 * 24 * time.Hour)
	year := now.Add(365 * 24 * time.Hour)

	cfg := partner.Config{ProductSub: partner.DefaultProductSub}
	cfg.ObfsUUID = partner.MaskObfs(uuid.MustParse("d8fc0859-c1a4-4d29-94e1-4fdea70ff8b8"))

	trial := brigade(t, db, "trial", nil, 24537000000001, 0)
	paidShort := brigade(t, db, "paid", &now, 24537000000002, 0)
	expired := brigade(t, db, "expired", nil, 24537000000003, 0)
	vipOnly := brigade(t, db, "", nil, 0, 24537000000004) // never claimed PRO, buys it outright
	oldUser := brigade(t, db, "", nil, 0, 24537000000001) // the trial brigadier's older VIP brigade = older billing user
	stranger := uuid.New()                                // not a brigade at all

	sub := func(user uuid.UUID, good, product string, until time.Time) partner.Good {
		return partner.Good{UserID: cfg.UserID(user), GoodID: good, ProductID: product, Provider: "Gatepay", Expiry: until}
	}

	feed := []partner.Good{
		sub(paidShort, "r1", partner.DefaultProductSub[0], month), // renewal: paid_until moves
		sub(expired, "e1", partner.DefaultProductSub[1], year),    // paid again
		sub(vipOnly, "v1", partner.DefaultProductSub[2], month),   // outright, chat copied from VIP
		sub(oldUser, "o1", partner.DefaultProductSub[0], month),   // lands on the older billing user: goes to the trial brigade
		sub(stranger, "s1", partner.DefaultProductSub[0], month),  // orphan
	}

	res, err := Apply(ctx, db, Collect(feed, cfg, now), now)
	if err != nil {
		t.Fatal(err)
	}

	if res.Started != 3 || res.Extended != 1 || res.Created != 1 || res.Reattributed != 1 || res.Orphans != 1 || res.Unchanged != 0 {
		t.Fatalf("result: %+v", res)
	}

	if state, until, fin := proRow(t, db, paidShort); state != "paid" || until == nil || !until.Equal(month) || fin {
		t.Fatalf("renewal: %s %v %v", state, until, fin)
	}

	if state, until, _ := proRow(t, db, expired); state != "paid" || until == nil || !until.Equal(year) {
		t.Fatalf("expired -> paid: %s %v", state, until)
	}

	if state, _, _ := proRow(t, db, vipOnly); state != "paid" {
		t.Fatalf("outright: %s", state)
	}

	var copied int
	if err := db.QueryRow(ctx, "SELECT count(*) FROM head.pro_telegram_ids WHERE brigade_id = $1 AND telegram_id = 24537000000004", vipOnly).Scan(&copied); err != nil || copied != 1 {
		t.Fatalf("chat copy: %d %v", copied, err)
	}

	if state, until, _ := proRow(t, db, trial); state != "paid" || until == nil || !until.Equal(month) {
		t.Fatalf("reattributed to the trial brigade: %s %v", state, until)
	}

	if _, err := db.Exec(ctx, "SELECT 1 FROM head.brigadier_pro WHERE brigade_id = $1", oldUser); err != nil {
		t.Fatal(err)
	}

	var oldRows int
	db.QueryRow(ctx, "SELECT count(*) FROM head.brigadier_pro WHERE brigade_id = $1", oldUser).Scan(&oldRows)

	if oldRows != 0 {
		t.Fatal("the older billing user's brigade must not get a PRO row")
	}

	// pushes: one pro.paid_started per newly paid brigade, none for the renewal
	if pushes(t, db, paidShort) != 0 || pushes(t, db, expired) != 1 || pushes(t, db, vipOnly) != 1 || pushes(t, db, trial) != 1 {
		t.Fatal("pushes")
	}

	var untilVar string
	if err := db.QueryRow(ctx, "SELECT vars->>'until' FROM head.push_messages WHERE brigade_id = $1 AND event_type = $2", trial, EventPaidStarted).Scan(&untilVar); err != nil || untilVar != month.Format("02.01.2006") {
		t.Fatalf("push vars: %q %v", untilVar, err)
	}

	// the same feed again: nothing changes
	res2, err := Apply(ctx, db, Collect(feed, cfg, now), now)
	if err != nil || res2.Changed() != 0 || res2.Unchanged != 4 || res2.Orphans != 1 {
		t.Fatalf("second pass: %+v %v", res2, err)
	}

	if !strings.Contains(strings.Join(res.Notes, "\n"), "orphan: user "+cfg.UserID(stranger).String()) {
		t.Fatalf("notes: %v", res.Notes)
	}
}

// A subscription good on a billing user that a brigade is bound to
// (billinguser, patch 031) pays that brigade, not the one the user id decodes
// to: the person's first-ever reservation holds their Telegram id for life.
func TestApplyBoundUser(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
	month := now.Add(30 * 24 * time.Hour)
	cfg := partner.Config{ProductSub: partner.DefaultProductSub}
	cfg.ObfsUUID = partner.MaskObfs(uuid.MustParse("d8fc0859-c1a4-4d29-94e1-4fdea70ff8b8"))

	trial := brigade(t, db, "trial", nil, 24537000000011, 0)
	oldOne := brigade(t, db, "", nil, 0, 0) // the stale reservation whose user holds the Telegram id; no chat rows at all
	holder := cfg.UserID(oldOne)

	if _, err := db.Exec(ctx, "INSERT INTO head.brigadier_billing_users (brigade_id, user_id, source) VALUES ($1, $2, 'test')", trial, holder); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Exec(ctx, "DELETE FROM head.brigadier_billing_users WHERE brigade_id = $1", trial) })

	feed := []partner.Good{{UserID: holder, GoodID: "b1", ProductID: partner.DefaultProductSub[0], Provider: "Gatepay", Expiry: month}}

	res, err := Apply(ctx, db, Collect(feed, cfg, now), now)
	if err != nil {
		t.Fatal(err)
	}

	if res.Bound != 1 || res.Started != 1 || res.Created != 0 || res.Reattributed != 0 || res.Orphans != 0 {
		t.Fatalf("result: %+v", res)
	}

	if state, until, _ := proRow(t, db, trial); state != "paid" || until == nil || !until.Equal(month) {
		t.Fatalf("bound brigade: %s %v", state, until)
	}

	var stale int
	if err := db.QueryRow(ctx, "SELECT count(*) FROM head.brigadier_pro WHERE brigade_id = $1", oldOne).Scan(&stale); err != nil || stale != 0 {
		t.Fatalf("the stale reservation got a PRO row: %d %v", stale, err)
	}
}
