package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/vpngen/ministry/internal/prokeys"
	"github.com/vpngen/ministry/internal/prokeys/prokeystest"
)

const (
	testBasic = "6483dac0-72a3-43b5-9e9b-85e55ed19bdb"
	testUnlim = "fb920f9a-c967-42dd-a452-7d7f568b4eea"
)

func TestKeysStep(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	f := newFixture(t, db)
	now := time.Now().UTC()
	until := now.Add(10 * 24 * time.Hour)

	paid := f.proBrigade(t, db, "paid", nil, &until)
	trial := f.proBrigade(t, db, "trial", &until, nil)
	ended := f.proBrigade(t, db, "expired", nil, nil)

	fake := prokeystest.New(testBasic, testUnlim)
	fake.Cfg.IssueURL = "" // no issue endpoint yet: nothing is issued

	fake.Set(fake.Cfg.UserID(paid), fake.Good(fake.Cfg.UserID(paid), "p1", testBasic, prokeystest.Content("VPN_p1", "p1.example")))
	fake.Set(fake.Cfg.UserID(ended), fake.Good(fake.Cfg.UserID(ended), "e1", testUnlim, prokeystest.Content("VPN_e1", "e1.example")))

	cfg := config{keysSyncEvery: 10 * time.Minute, partnerMax: 20, includedKeys: 3, silent: true}

	// run 1: the paid and trial brigades are pulled (the ended one is not PRO any more, nothing stored for it yet)
	if err := runKeys(ctx, db, fake, now, cfg); err != nil {
		t.Fatalf("run 1: %s", err)
	}

	rows, _ := prokeys.List(ctx, db, paid)
	if len(rows) != 1 || !rows[0].Active() || rows[0].Host() != "p1.example" {
		t.Fatalf("paid keys after run 1: %+v", rows)
	}

	if rows, _ := prokeys.List(ctx, db, trial); len(rows) != 0 {
		t.Fatalf("trial keys after run 1: %+v", rows)
	}

	if len(fake.Issued) != 0 || len(fake.Revoked) != 0 {
		t.Fatalf("run 1 must neither issue nor revoke: %v %v", fake.Issued, fake.Revoked)
	}

	// a key added at the partner meanwhile: not pulled before the window passes, pulled after
	fake.Set(fake.Cfg.UserID(paid),
		fake.Good(fake.Cfg.UserID(paid), "p1", testBasic, prokeystest.Content("VPN_p1", "p1.example")),
		fake.Good(fake.Cfg.UserID(paid), "p2", testUnlim, prokeystest.Content("VPN_p2", "p2.example")))

	if err := runKeys(ctx, db, fake, now.Add(time.Minute), cfg); err != nil {
		t.Fatalf("run 2: %s", err)
	}

	if rows, _ := prokeys.List(ctx, db, paid); len(rows) != 1 {
		t.Fatalf("run 2 inside the window must not pull: %+v", rows)
	}

	if err := runKeys(ctx, db, fake, now.Add(11*time.Minute), cfg); err != nil {
		t.Fatalf("run 3: %s", err)
	}

	if rows, _ := prokeys.List(ctx, db, paid); len(rows) != 2 {
		t.Fatalf("run 3 after the window must pull: %+v", rows)
	}

	// the paid brigade expires: its keys are revoked one by one, a failure is retried next run
	if _, err := db.Exec(ctx, "UPDATE head.brigadier_pro SET state = 'expired' WHERE brigade_id = $1", paid); err != nil {
		t.Fatal(err)
	}

	fake.FailGoods["p2"] = true

	if err := runKeys(ctx, db, fake, now.Add(22*time.Minute), cfg); err != nil {
		t.Fatalf("run 4: %s", err)
	}

	if len(fake.Revoked) != 1 || fake.Revoked[0] != "p1" {
		t.Fatalf("run 4 revoked: %v", fake.Revoked)
	}

	fake.FailGoods["p2"] = false

	if err := runKeys(ctx, db, fake, now.Add(23*time.Minute), cfg); err != nil {
		t.Fatalf("run 5: %s", err)
	}

	if len(fake.Revoked) != 2 || fake.Revoked[1] != "p2" {
		t.Fatalf("run 5 revoked: %v", fake.Revoked)
	}

	rows, _ = prokeys.List(ctx, db, paid)
	for _, r := range rows {
		if r.Active() {
			t.Fatalf("expired brigade keeps an active key: %+v", r)
		}
	}

	// the brigade that was already expired never had rows: nothing to revoke there
	for _, g := range fake.Revoked {
		if g == "e1" {
			t.Fatal("e1 was never stored, must not be revoked")
		}
	}

	// the partner gets an issue endpoint: the trial brigade receives its included Basic keys once
	fake.Cfg.IssueURL = "https://fake/issue"

	if err := runKeys(ctx, db, fake, now.Add(40*time.Minute), cfg); err != nil {
		t.Fatalf("run 6: %s", err)
	}

	rows, _ = prokeys.List(ctx, db, trial)
	if n := len(rows); n != 3 {
		t.Fatalf("trial included keys: %d rows %+v", n, rows)
	}

	for _, r := range rows {
		if r.Kind != "basic" || !r.Active() || r.VLESS == "" {
			t.Fatalf("included key: %+v", r)
		}
	}

	issued := len(fake.Issued)

	if err := runKeys(ctx, db, fake, now.Add(41*time.Minute), cfg); err != nil {
		t.Fatalf("run 7: %s", err)
	}

	if len(fake.Issued) != issued {
		t.Fatalf("included set must be issued once: %v", fake.Issued)
	}

	var info string
	if err := db.QueryRow(ctx, "SELECT event_info FROM head.brigadier_pro_actions WHERE brigade_id = $1 AND event_name = $2", trial, ActionKeysIncluded).Scan(&info); err != nil || !strings.Contains(info, "3 issued") {
		t.Fatalf("keys_included action: %q %v", info, err)
	}

	// the expired brigades never get an included set
	for _, c := range fake.Issued {
		if strings.HasPrefix(c, fake.Cfg.UserID(paid).String()) || strings.HasPrefix(c, fake.Cfg.UserID(ended).String()) {
			t.Fatalf("issued for an ended brigade: %s", c)
		}
	}
}
