package procards

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TEST_DB_URL=postgres://postgres@127.0.0.1:54329/vgdept go test ./internal/procards
// (schema with patches 028 and 030).
func testDB(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()

	url := os.Getenv("TEST_DB_URL")
	if url == "" {
		t.Skip("TEST_DB_URL not set")
	}

	db, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatalf("connect: %s", err)
	}

	batch := "test-" + uuid.NewString()[:8]

	t.Cleanup(func() {
		db.Exec(context.Background(), "DELETE FROM head.pro_cards WHERE batch = $1", batch)
		db.Close()
	})

	return db, batch
}

func newBrigade(t *testing.T, db *pgxpool.Pool) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	id := uuid.New()

	if _, err := db.Exec(ctx, "INSERT INTO head.brigadiers_ids (brigade_id, created_at) VALUES ($1, NOW() AT TIME ZONE 'UTC')", id); err != nil {
		t.Fatalf("fixture: %s", err)
	}

	t.Cleanup(func() {
		for _, tbl := range []string{"pro_cards", "push_messages", "brigadier_pro_actions", "brigadiers_ids"} {
			db.Exec(ctx, "DELETE FROM head."+tbl+" WHERE brigade_id = $1", id)
		}
	})

	return id
}

func TestImportAndGive(t *testing.T) {
	db, batch := testDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	links := []ImportRow{
		{GiftID: "g1", Link: "https://t.me/cards?start=" + batch + "-1"},
		{GiftID: "g2", Link: "https://t.me/cards?start=" + batch + "-2"},
	}

	st, err := Import(ctx, db, links, PoolPro, batch)
	if err != nil || st.Inserted != 2 || st.Duplicates != 0 {
		t.Fatalf("import: %+v, %v", st, err)
	}

	// the same file again: nothing new
	st, err = Import(ctx, db, links, PoolPro, batch)
	if err != nil || st.Inserted != 0 || st.Duplicates != 2 {
		t.Fatalf("re-import: %+v, %v", st, err)
	}

	a, b, c := newBrigade(t, db), newBrigade(t, db), newBrigade(t, db)

	const chatA, chatB = 24537000000101, 24537000000102

	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}

	card, err := Give(ctx, tx, a, chatA, now, "test")
	if err != nil {
		t.Fatalf("give a: %v", err)
	}

	if card.Link != links[0].Link || card.Status() != "given" {
		t.Fatalf("card a = %+v", card)
	}

	// the same brigade again, same transaction: refused, nothing failed
	if _, err := Give(ctx, tx, a, chatA, now, "test"); !errors.Is(err, ErrHasCard) {
		t.Fatalf("give a twice: %v", err)
	}

	// another brigade of the same chat: refused and journaled
	if _, err := Give(ctx, tx, b, chatA, now, "test"); !errors.Is(err, ErrChatHasCard) {
		t.Fatalf("give b on chat a: %v", err)
	}

	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	var (
		url      string
		skipNote string
	)

	if err := db.QueryRow(ctx, "SELECT vars->>'card_url' FROM head.push_messages WHERE brigade_id = $1 AND event_type = $2", a, EventCard).Scan(&url); err != nil || url != links[0].Link {
		t.Fatalf("push vars: %q, %v", url, err)
	}

	if err := db.QueryRow(ctx, "SELECT event_info FROM head.brigadier_pro_actions WHERE brigade_id = $1 AND event_name = $2", b, ActionCard).Scan(&skipNote); err != nil || skipNote == "" {
		t.Fatalf("skip journal: %q, %v", skipNote, err)
	}

	got, ok, err := ForBrigade(ctx, db, a)
	if err != nil || !ok || got.CardID != card.CardID || !got.TelegramID.Valid || got.TelegramID.Int64 != chatA {
		t.Fatalf("for brigade: %+v %v %v", got, ok, err)
	}

	// second card to a second chat, then the pool is empty
	if _, err := GiveToBrigade(ctx, db, c, now, "test"); !errors.Is(err, ErrNoChat) {
		t.Fatalf("give without chat: %v", err)
	}

	if _, err := db.Exec(ctx, "INSERT INTO head.free_telegram_ids (brigade_id, telegram_id, lang) VALUES ($1, $2, 'en')", c, chatB); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Exec(ctx, "DELETE FROM head.free_telegram_ids WHERE brigade_id = $1", c) })

	if card, err := GiveToBrigade(ctx, db, c, now, "test"); err != nil || card.Link != links[1].Link {
		t.Fatalf("give c: %+v, %v", card, err)
	}

	d := newBrigade(t, db)
	tx, _ = db.Begin(ctx)
	if _, err := Give(ctx, tx, d, 24537000000103, now, "test"); !errors.Is(err, ErrPoolEmpty) {
		t.Fatalf("empty pool: %v", err)
	}
	tx.Rollback(ctx)

	cards, err := List(ctx, db, "given", "", 100)
	if err != nil {
		t.Fatal(err)
	}

	var mine int
	for _, c := range cards {
		if c.Batch == batch {
			mine++
		}
	}
	if mine != 2 {
		t.Fatalf("given cards of the batch = %d, want 2", mine)
	}

	if err := Disable(ctx, db, card.CardID, "x"); !errors.Is(err, ErrNotFree) {
		t.Fatalf("disable a given card: %v", err)
	}
}

func TestSweep(t *testing.T) {
	db, batch := testDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	if _, err := Import(ctx, db, []ImportRow{{Link: "https://t.me/cards?start=" + batch + "-s1"}}, PoolPro, batch); err != nil {
		t.Fatal(err)
	}

	paid, trial, noChat, later := newBrigade(t, db), newBrigade(t, db), newBrigade(t, db), newBrigade(t, db)

	for _, q := range []struct {
		sql  string
		args []any
	}{
		{"INSERT INTO head.brigadier_pro (brigade_id, state, paid_until) VALUES ($1, 'paid', NULL)", []any{paid}},
		{"INSERT INTO head.brigadier_pro (brigade_id, state, trial_until) VALUES ($1, 'trial', $2)", []any{trial, now.Add(24 * time.Hour)}},
		{"INSERT INTO head.brigadier_pro (brigade_id, state, paid_until) VALUES ($1, 'paid', $2)", []any{noChat, now.Add(24 * time.Hour)}},
		{"INSERT INTO head.brigadier_pro (brigade_id, state, paid_until) VALUES ($1, 'paid', $2)", []any{later, now.Add(24 * time.Hour)}},
		{"INSERT INTO head.pro_telegram_ids (brigade_id, telegram_id) VALUES ($1, 24537000000201)", []any{paid}},
		{"INSERT INTO head.pro_telegram_ids (brigade_id, telegram_id) VALUES ($1, 24537000000202)", []any{trial}},
	} {
		if _, err := db.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("fixture %s: %s", q.sql[:50], err)
		}
	}

	t.Cleanup(func() {
		for _, id := range []uuid.UUID{paid, trial, noChat, later} {
			db.Exec(ctx, "DELETE FROM head.pro_telegram_ids WHERE brigade_id = $1", id)
			db.Exec(ctx, "DELETE FROM head.brigadier_pro WHERE brigade_id = $1", id)
		}
	})

	res, err := Sweep(ctx, db, now, 10)
	if err != nil {
		t.Fatal(err)
	}

	if res.Given != 1 || res.Skipped != 0 || res.PoolEmpty {
		t.Fatalf("sweep 1: %+v", res)
	}

	if _, ok, _ := ForBrigade(ctx, db, paid); !ok {
		t.Fatal("paid brigade with a chat got no card")
	}

	for _, id := range []uuid.UUID{trial, noChat} {
		if _, ok, _ := ForBrigade(ctx, db, id); ok {
			t.Fatalf("brigade %s must not get a card", id)
		}
	}

	// a paid brigade whose chat appears later waits for the pool
	if _, err := db.Exec(ctx, "INSERT INTO head.pro_telegram_ids (brigade_id, telegram_id) VALUES ($1, 24537000000203)", later); err != nil {
		t.Fatal(err)
	}

	res, err = Sweep(ctx, db, now, 10)
	if err != nil || res.Given != 0 || !res.PoolEmpty {
		t.Fatalf("sweep 2: %+v, %v", res, err)
	}

	// refill: the waiting brigade is served, nobody else twice
	if _, err := Import(ctx, db, []ImportRow{{Link: "https://t.me/cards?start=" + batch + "-s2"}}, PoolPro, batch); err != nil {
		t.Fatal(err)
	}

	res, err = Sweep(ctx, db, now, 10)
	if err != nil || res.Given != 1 || res.PoolEmpty || res.Free != 0 {
		t.Fatalf("sweep 3: %+v, %v", res, err)
	}

	res, err = Sweep(ctx, db, now, 10)
	if err != nil || res.Given != 0 || res.PoolEmpty {
		t.Fatalf("sweep 4 (nothing waits): %+v, %v", res, err)
	}
}

// TestGift: a campaign pool is apart from the PRO pool (the sweep never takes
// from it, a gift never spends the PRO stock), a gift resolves the chat's
// brigade from the chat tables, a dry run writes nothing, and the one-card-
// per-chat rule holds across pools.
func TestGift(t *testing.T) {
	db, batch := testDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	pool := "gift-" + batch

	if _, err := Import(ctx, db, []ImportRow{
		{GiftID: "c1", Link: "https://t.me/cards?start=" + batch + "-g1"},
		{GiftID: "c2", Link: "https://t.me/cards?start=" + batch + "-g2"},
	}, pool, batch); err != nil {
		t.Fatal(err)
	}

	if _, err := Import(ctx, db, []ImportRow{{Link: "https://t.me/x?start=" + batch}}, "bad pool", batch); !errors.Is(err, ErrBadPool) {
		t.Fatalf("import into a bad pool name: %v", err)
	}

	paid, free, vipOld, vipNew := newBrigade(t, db), newBrigade(t, db), newBrigade(t, db), newBrigade(t, db)

	const chatPaid, chatFree, chatVIP, chatUnknown = 24537000000301, 24537000000302, 24537000000303, 24537000000304

	// registered before the fixtures: a failing fixture must not leave rows
	// that block newBrigade's cleanup of brigadiers_ids
	t.Cleanup(func() {
		for _, id := range []uuid.UUID{paid, free, vipOld, vipNew} {
			for _, tbl := range []string{"pro_telegram_ids", "free_telegram_ids", "vip_telegram_ids", "brigadier_pro", "deleted_brigadiers", "brigadiers"} {
				db.Exec(ctx, "DELETE FROM head."+tbl+" WHERE brigade_id = $1", id)
			}
		}
	})

	for _, q := range []struct {
		sql  string
		args []any
	}{
		{"INSERT INTO head.brigadier_pro (brigade_id, state, paid_until) VALUES ($1, 'paid', NULL)", []any{paid}},
		{"INSERT INTO head.pro_telegram_ids (brigade_id, telegram_id) VALUES ($1, $2)", []any{paid, chatPaid}},
		{"INSERT INTO head.free_telegram_ids (brigade_id, telegram_id, lang) VALUES ($1, $2, 'en')", []any{free, chatFree}},
		// the same chat owns an older deleted VIP brigade and a newer live one
		{"INSERT INTO head.vip_telegram_ids (brigade_id, telegram_id, update_time) VALUES ($1, $2, $3)", []any{vipOld, chatVIP, now.Add(-48 * time.Hour)}},
		{"INSERT INTO head.vip_telegram_ids (brigade_id, telegram_id, update_time) VALUES ($1, $2, $3)", []any{vipNew, chatVIP, now.Add(-24 * time.Hour)}},
		// brigadiers rows for the name lookup; vipOld is deleted
		{"INSERT INTO head.brigadiers (brigade_id, brigadier, person) VALUES ($1, $2, '{}')", []any{paid, "name-paid"}},
		{"INSERT INTO head.brigadiers (brigade_id, brigadier, person) VALUES ($1, $2, '{}')", []any{free, "name-free"}},
		{"INSERT INTO head.brigadiers (brigade_id, brigadier, person) VALUES ($1, $2, '{}')", []any{vipOld, "name-vip-old"}},
		{"INSERT INTO head.brigadiers (brigade_id, brigadier, person) VALUES ($1, $2, '{}')", []any{vipNew, "name-vip-new"}},
		{"INSERT INTO head.deleted_brigadiers (brigade_id, realm_id, reason) VALUES ($1, $2, 'test')", []any{vipOld, uuid.New()}},
	} {
		if _, err := db.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("fixture %s: %s", q.sql[:40], err)
		}
	}

	// the sweep sees an empty PRO pool although the campaign pool is full
	res, err := Sweep(ctx, db, now, 10)
	if err != nil || res.Given != 0 || !res.PoolEmpty {
		t.Fatalf("sweep with only campaign cards: %+v, %v", res, err)
	}

	if st, err := CountPool(ctx, db, pool); err != nil || st.Free != 2 {
		t.Fatalf("campaign pool after the sweep: %+v, %v", st, err)
	}

	// a campaign may not spend the PRO pool
	if _, err := Gift(ctx, db, PoolPro, chatFree, now, "test", false); !errors.Is(err, ErrBadPool) {
		t.Fatalf("gift from the PRO pool: %v", err)
	}

	// dry run: the answer of a real run, nothing written
	g, err := Gift(ctx, db, pool, chatFree, now, "test", true)
	if err != nil || g.BrigadeID != free || g.Deleted || g.Card.Link == "" {
		t.Fatalf("dry gift: %+v, %v", g, err)
	}

	if _, ok, _ := ForBrigade(ctx, db, free); ok {
		t.Fatal("dry run gave a card")
	}

	var pushes int
	if err := db.QueryRow(ctx, "SELECT count(*) FROM head.push_messages WHERE brigade_id = $1", free).Scan(&pushes); err != nil || pushes != 0 {
		t.Fatalf("dry run queued %d pushes, %v", pushes, err)
	}

	// the real thing: card, push pro.card_gift with the link, journal
	g, err = Gift(ctx, db, pool, chatFree, now, "test", false)
	if err != nil || g.BrigadeID != free || g.Card.Pool != pool {
		t.Fatalf("gift: %+v, %v", g, err)
	}

	var url string
	if err := db.QueryRow(ctx, "SELECT vars->>'card_url' FROM head.push_messages WHERE brigade_id = $1 AND event_type = $2", free, EventCardGift).Scan(&url); err != nil || url != g.Card.Link {
		t.Fatalf("gift push: %q, %v", url, err)
	}

	// the same chat again: refused, across pools too
	if _, err := Gift(ctx, db, pool, chatFree, now, "test", false); !errors.Is(err, ErrHasCard) {
		t.Fatalf("second gift to the same chat: %v", err)
	}

	// a chat the ministry does not know
	if _, err := Gift(ctx, db, pool, chatUnknown, now, "test", false); !errors.Is(err, ErrNoBrigade) {
		t.Fatalf("gift to an unknown chat: %v", err)
	}

	// several brigades of one chat: the live one wins over the older deleted one
	g, err = Gift(ctx, db, pool, chatVIP, now, "test", false)
	if err != nil || g.BrigadeID != vipNew || g.Deleted {
		t.Fatalf("gift to a chat with two brigades: %+v, %v", g, err)
	}

	// the pool is spent; the PRO brigade had nothing to do with it
	if _, err := Gift(ctx, db, pool, chatPaid, now, "test", false); !errors.Is(err, ErrPoolEmpty) {
		t.Fatalf("gift from a spent pool: %v", err)
	}

	pools, err := Pools(ctx, db)
	if err != nil {
		t.Fatal(err)
	}

	var found bool
	for _, p := range pools {
		if p.Pool == pool {
			found = true
			if p.Free != 0 || p.Given != 2 {
				t.Fatalf("pool stats: %+v", p)
			}
		}
	}

	if !found {
		t.Fatalf("pool %q missing from %+v", pool, pools)
	}

	if cards, err := List(ctx, db, "given", pool, 10); err != nil || len(cards) != 2 {
		t.Fatalf("list of the pool: %d, %v", len(cards), err)
	}

	// direct hand-outs: a chat without a brigade, no push, release puts the card back
	if _, err := Import(ctx, db, []ImportRow{{Link: "https://t.me/cards?start=" + batch + "-g3"}}, pool, batch); err != nil {
		t.Fatal(err)
	}

	if _, err := GiftDirect(ctx, db, PoolPro, chatUnknown, now, "test", false); !errors.Is(err, ErrBadPool) {
		t.Fatalf("direct from the PRO pool: %v", err)
	}

	// dry: the card stays free
	if c, err := GiftDirect(ctx, db, pool, chatUnknown, now, "test", true); err != nil || c.Link == "" || c.Status() != "direct" {
		t.Fatalf("dry direct: %+v, %v", c, err)
	}

	if st, _ := CountPool(ctx, db, pool); st.Free != 1 || st.Given != 2 {
		t.Fatalf("after dry direct: %+v", st)
	}

	c, err := GiftDirect(ctx, db, pool, chatUnknown, now, "test", false)
	if err != nil || c.Status() != "direct" || !c.TelegramID.Valid || c.TelegramID.Int64 != chatUnknown {
		t.Fatalf("direct: %+v, %v", c, err)
	}

	if st, _ := CountPool(ctx, db, pool); st.Free != 0 || st.Given != 3 || st.Disabled != 0 {
		t.Fatalf("after direct: %+v", st)
	}

	if cards, err := List(ctx, db, "direct", pool, 10); err != nil || len(cards) != 1 || cards[0].CardID != c.CardID {
		t.Fatalf("list direct: %d, %v", len(cards), err)
	}

	// the same chat again: one card per chat, across the two ways
	if _, err := GiftDirect(ctx, db, pool, chatUnknown, now, "test", false); !errors.Is(err, ErrChatHasCard) {
		t.Fatalf("second direct to the same chat: %v", err)
	}

	if _, err := GiftDirect(ctx, db, pool, chatFree, now, "test", false); !errors.Is(err, ErrChatHasCard) {
		t.Fatalf("direct to a chat with a pushed card: %v", err)
	}

	// release: only direct cards go back
	if err := Release(ctx, db, g.Card.CardID, "x"); !errors.Is(err, ErrNotDirect) {
		t.Fatalf("release of a brigade card: %v", err)
	}

	if err := Release(ctx, db, c.CardID, "undelivered"); err != nil {
		t.Fatalf("release: %v", err)
	}

	if st, _ := CountPool(ctx, db, pool); st.Free != 1 || st.Given != 2 {
		t.Fatalf("after release: %+v", st)
	}

	if err := Release(ctx, db, c.CardID, "again"); !errors.Is(err, ErrNotDirect) {
		t.Fatalf("release twice: %v", err)
	}

	// and the chat may get one again
	if c2, err := GiftDirect(ctx, db, pool, chatUnknown, now, "test", false); err != nil || c2.CardID != c.CardID {
		t.Fatalf("direct after release: %+v, %v", c2, err)
	}
}
