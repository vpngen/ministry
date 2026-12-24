package main

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/vpngen/ministry/internal/procards"
)

func TestGiveCardsStep(t *testing.T) {
	db := testDB(t)
	f := newFixture(t, db)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	batch := "test-" + uuid.NewString()[:8]

	t.Cleanup(func() { db.Exec(ctx, "DELETE FROM head.pro_cards WHERE batch = $1", batch) })

	if _, err := procards.Import(ctx, db, []procards.ImportRow{{Link: "https://t.me/cards?start=" + batch}}, procards.PoolPro, batch); err != nil {
		t.Fatal(err)
	}

	paidUntil := now.Add(20 * 24 * time.Hour)
	paid := f.proBrigade(t, db, "paid", nil, &paidUntil)
	trialUntil := now.Add(5 * 24 * time.Hour)
	trial := f.proBrigade(t, db, "trial", &trialUntil, nil)

	for _, id := range []uuid.UUID{paid, trial} {
		if _, err := db.Exec(ctx, "INSERT INTO head.free_telegram_ids (brigade_id, telegram_id, lang) VALUES ($1, $2, 'ru')", id, 24537000000300+int64(id[0])); err != nil {
			t.Fatal(err)
		}
	}

	cfg := config{cardsPerRun: 20, cardsLowWater: 10, silent: true}

	if err := giveCards(ctx, db, now, cfg); err != nil {
		t.Fatal(err)
	}

	if got := pushes(t, db, paid); len(got) != 1 || got[0] != procards.EventCard {
		t.Fatalf("paid pushes = %v, want [%s]", got, procards.EventCard)
	}

	if got := pushes(t, db, trial); len(got) != 0 {
		t.Fatalf("trial pushes = %v, want none", got)
	}

	// off switch
	later := f.proBrigade(t, db, "paid", nil, &paidUntil)
	if _, err := db.Exec(ctx, "INSERT INTO head.free_telegram_ids (brigade_id, telegram_id, lang) VALUES ($1, 24537000000399, 'ru')", later); err != nil {
		t.Fatal(err)
	}

	if err := giveCards(ctx, db, now, config{cardsPerRun: 0, silent: true}); err != nil {
		t.Fatal(err)
	}

	if got := pushes(t, db, later); len(got) != 0 {
		t.Fatalf("PRO_CARDS_PER_RUN=0 must not give cards: %v", got)
	}
}
