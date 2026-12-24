package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/vpngen/ministry/internal/partner"
	"github.com/vpngen/ministry/internal/probill"
	"github.com/vpngen/ministry/internal/proledger"
)

// applyBilling is step 0 (PRO_STATE_TRIAL.md 8.2 item 3): the partner's
// paid-users feed, filtered to the PRO subscription products, makes brigades
// paid until the good's expiry (internal/probill). One feed call per run,
// the same host ckvip polls every minute. A partner failure is logged and
// retried next run; a database error stops the run.
func applyBilling(ctx context.Context, db *pgxpool.Pool, client *partner.Client, cfg config, now time.Time) error {
	if !cfg.billing {
		return nil
	}

	feed, _, err := client.Feed(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: billing: feed: %s\n", LogTag, err)

		return nil
	}

	claims := probill.Collect(feed, cfg.partner, now)

	// the ledger hooks (internal/proledger) ride on the same transactions
	var prices *proledger.Prices
	if cfg.invoices {
		prices = &cfg.prices
	}

	res, err := probill.ApplyWithPrices(ctx, db, claims, now, prices)
	if err != nil {
		return fmt.Errorf("billing: %w", err)
	}

	for _, note := range res.Notes {
		fmt.Fprintf(os.Stderr, "%s: billing: %s\n", LogTag, note)
	}

	if !cfg.silent || res.Changed() > 0 {
		fmt.Fprintf(os.Stderr, "%s: billing: %d goods in the feed, %d subscription claims: %d paid, %d renewed, %d bought outright, %d via a bound billing user, %d via an older billing user, %d unchanged, %d orphans\n",
			LogTag, len(feed), len(claims), res.Started, res.Extended, res.Created, res.Bound, res.Reattributed, res.Unchanged, res.Orphans)
	}

	return nil
}
