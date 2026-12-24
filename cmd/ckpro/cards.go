package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/vpngen/ministry/internal/procards"
)

// Generator Cards (step 6, CARDS.md): every run hands a card link from the
// PRO pool of head.pro_cards (pool 'pro'; campaign pools of proctl card -gift
// are never touched) to each brigade that is paid PRO, has a chat and no card yet,
// at most PRO_CARDS_PER_RUN per run (0 = off). The VIP upgrade gets its card
// from protrial already; this catches manual proon after a payment and trials
// that were paid for. An empty pool is logged every run until proctl card
// -import refills it; a low pool is logged below PRO_CARDS_LOW_WATER.
func giveCards(ctx context.Context, db *pgxpool.Pool, now time.Time, cfg config) error {
	if cfg.cardsPerRun <= 0 {
		return nil
	}

	res, err := procards.Sweep(ctx, db, now, cfg.cardsPerRun)
	if err != nil {
		return fmt.Errorf("cards: %w", err)
	}

	if !cfg.silent || res.Given > 0 || res.Skipped > 0 {
		fmt.Fprintf(os.Stderr, "%s: cards: %d given, %d skipped (chat had one), %d free\n", LogTag, res.Given, res.Skipped, res.Free)
	}

	switch {
	case res.PoolEmpty:
		fmt.Fprintf(os.Stderr, "%s: WARNING: PRO card pool is empty and paid brigades wait for a card: proctl card -import <csv>\n", LogTag)
	case res.Free <= cfg.cardsLowWater:
		fmt.Fprintf(os.Stderr, "%s: WARNING: PRO card pool low: %d free (PRO_CARDS_LOW_WATER=%d)\n", LogTag, res.Free, cfg.cardsLowWater)
	}

	return nil
}
