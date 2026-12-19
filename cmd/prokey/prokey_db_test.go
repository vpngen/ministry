package main

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/vpngen/ministry/internal/partner"
	"github.com/vpngen/ministry/internal/prokeys"
	"github.com/vpngen/ministry/internal/prokeys/prokeystest"
)

const (
	basic = "6483dac0-72a3-43b5-9e9b-85e55ed19bdb"
	unlim = "fb920f9a-c967-42dd-a452-7d7f568b4eea"
)

// TEST_DB_URL=postgres://postgres@127.0.0.1:54329/vgdept go test ./cmd/prokey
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

// proBrigade: a brigade with a PRO row in the given state, owned by the covered Telegram id.
func proBrigade(t *testing.T, db *pgxpool.Pool, state string, tgid int64) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	id := uuid.New()

	for _, q := range []struct {
		sql  string
		args []any
	}{
		{"INSERT INTO head.brigadiers_ids (brigade_id, created_at) VALUES ($1, NOW() AT TIME ZONE 'UTC')", []any{id}},
		{"INSERT INTO head.brigadier_pro (brigade_id, state, trial_until, paid_until, finalizer) VALUES ($1, $2, NULL, NULL, true)", []any{id, state}},
		{"INSERT INTO head.pro_telegram_ids (brigade_id, telegram_id, lang) VALUES ($1, $2, 'ru')", []any{id, tgid}},
	} {
		if _, err := db.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("fixture: %s", err)
		}
	}

	t.Cleanup(func() {
		for _, tbl := range []string{"brigadier_pro_keys_sync", "brigadier_pro_keys", "brigadier_pro_actions", "pro_telegram_ids", "brigadier_pro", "brigadiers_ids"} {
			db.Exec(ctx, "DELETE FROM head."+tbl+" WHERE brigade_id = $1", id)
		}
	})

	return id
}

func TestProkey(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	now := time.Now().UTC()

	f := prokeystest.New(basic, unlim).AdminStyle()
	cfg := config{obfsUUID: f.Cfg.ObfsUUID, included: 3, includedKind: partner.KindUnlim, issueEvery: 10 * time.Minute, issuesPerDay: 5}

	const (
		tgidTrial int64 = 24537000000001 // covered ids, as the bot sends them
		tgidPaid  int64 = 24537000000002
	)

	trial := proBrigade(t, db, "trial", tgidTrial)
	paid := proBrigade(t, db, "paid", tgidPaid)

	// billing users: the trial brigadier's Telegram id is bound to the trial brigade,
	// the paid one's to the paid brigade, and a third id sits on a foreign billing user
	f.Users["1001"] = partner.AdminUser{DBID: 1, UserID: f.Cfg.UserID(trial), TelegramID: "1001"}
	f.Users["1002"] = partner.AdminUser{DBID: 2, UserID: f.Cfg.UserID(paid), TelegramID: "1002"}
	f.Users["1003"] = partner.AdminUser{DBID: 3, UserID: uuid.New(), TelegramID: "1003", Created: "2026-04-15"}

	base := args{tgid: tgidPaid, tg: "1002", bid: cfg.obfuscate(paid), kind: partner.KindBasic, request: "r-1"}

	// another chat's brigade
	a := base
	a.tgid = tgidTrial
	if answ := run(ctx, db, f, cfg, a, now); answ.Code != 403 || answ.Status != statusNotOwner {
		t.Fatalf("foreign brigade: %+v", answ)
	}

	// -bid omitted: the chat's only PRO brigade is taken
	a = base
	a.bid = uuid.Nil
	if answ := run(ctx, db, f, cfg, a, now); answ.Code != 200 || answ.Status != statusIssued || answ.Kind != partner.KindBasic || !answ.Stored || answ.Active != 1 || answ.KeyName == "" {
		t.Fatalf("extra key without -bid: %+v", answ)
	}

	// the interval: a second request right away is refused, nothing created
	a = base
	a.request = "r-2"
	if answ := run(ctx, db, f, cfg, a, now); answ.Code != 429 || answ.Status != statusRateLimited || answ.Until == "" || len(f.Issued) != 1 {
		t.Fatalf("interval: %+v %v", answ, f.Issued)
	}

	// later: allowed, the unlim kind
	a.kind = partner.KindUnlim
	if answ := run(ctx, db, f, cfg, a, now.Add(11*time.Minute)); answ.Code != 200 || answ.Kind != partner.KindUnlim || answ.Active != 2 {
		t.Fatalf("second key: %+v", answ)
	}

	// the daily cap: 5 requests per day counted on the journal (2 so far)
	for i := 3; i <= 5; i++ {
		a.request = "r-" + string(rune('0'+i))
		if answ := run(ctx, db, f, cfg, a, now.Add(time.Duration(11*i)*time.Minute)); answ.Code != 200 {
			t.Fatalf("request %d: %+v", i, answ)
		}
	}

	a.request = "r-6"
	if answ := run(ctx, db, f, cfg, a, now.Add(70*time.Minute)); answ.Code != 429 || answ.Status != statusRateLimited {
		t.Fatalf("daily cap: %+v", answ)
	}

	// a Telegram id on a foreign billing user: refused before anything is created
	a = base
	a.request = "r-7"
	a.tg = "1003"
	issuedBefore := len(f.Issued)
	if answ := run(ctx, db, f, cfg, a, now.Add(48*time.Hour)); answ.Code != 422 || answ.Status != statusBillingMismatch || len(f.Issued) != issuedBefore {
		t.Fatalf("mismatch: %+v", answ)
	}

	// trial brigade: no extra keys, but the included set
	a = args{tgid: tgidTrial, tg: "1001", bid: cfg.obfuscate(trial), kind: partner.KindBasic, request: "t-1"}
	if answ := run(ctx, db, f, cfg, a, now); answ.Code != 409 || answ.Status != statusNotPaid {
		t.Fatalf("extra key in trial: %+v", answ)
	}

	a.included = true
	if answ := run(ctx, db, f, cfg, a, now); answ.Code != 200 || answ.Status != statusIncluded || answ.Issued != 3 || answ.Had != 0 || answ.Active != 3 || answ.Kind != partner.KindUnlim {
		t.Fatalf("included set: %+v", answ)
	}

	for _, call := range f.Issued[len(f.Issued)-3:] {
		if call != "1001|"+unlim {
			t.Fatalf("included kind must follow PRO_INCLUDED_KIND: %v", f.Issued)
		}
	}

	// again: idempotent, nothing created
	issuedBefore = len(f.Issued)
	if answ := run(ctx, db, f, cfg, a, now); answ.Code != 200 || answ.Status != statusIncluded || answ.Issued != 0 || answ.Had != 3 || len(f.Issued) != issuedBefore {
		t.Fatalf("included set again: %+v", answ)
	}

	// the journal carries the marks and never the raw Telegram id
	rows, err := db.Query(ctx, "SELECT event_name || ': ' || event_info FROM head.brigadier_pro_actions WHERE brigade_id = $1 OR brigade_id = $2", trial, paid)
	if err != nil {
		t.Fatal(err)
	}

	var log string

	for rows.Next() {
		var s string
		rows.Scan(&s)
		log += s + "\n"
	}

	rows.Close()

	for _, want := range []string{prokeys.ActionKeysIncluded + ": included set complete: 3 issued", prokeys.ActionKeyRequested + ": extra basic key requested (request r-1)"} {
		if !contains(log, want) {
			t.Errorf("journal lacks %q:\n%s", want, log)
		}
	}

	for _, raw := range []string{"1001", "1002", "1003"} {
		if contains(log, "user "+raw) || contains(log, "telegram "+raw) {
			t.Errorf("journal leaks the raw Telegram id %s:\n%s", raw, log)
		}
	}
}

func contains(s, sub string) bool {
	return len(sub) > 0 && len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}

		return false
	})()
}
