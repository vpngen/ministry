// ckpro - the PRO state poller (mirror of ckvip for head.brigadier_pro).
//
// Every run, in this order:
//  0. the partner's paid-users feed (billing.go): a paid PRO subscription
//     good makes its brigade paid until the good's expiry, push
//     pro.paid_started once; renewals move paid_until (PRO_BILLING=off disables);
//  1. trials whose trial_until passed become expired (claim closed, push pro.trial_ended);
//  2. paid periods older than paid_until + PRO_GRACE_DAYS become expired (push pro.expired);
//  3. the push series is queued once per brigade and event: tips pro.trial_day1,
//     _day3, _day5, _day7, _day10 counted from the trial start, countdown
//     pro.trial_2d and pro.trial_1d from the trial end, pro.paid_3d before a paid end
//     (the day-0 guide push is queued by protrial, the day-0 welcome is the bot's answer);
//  4. rows the node does not reflect yet (finalizer = false) are relayed to the
//     brigade's realm: proon -id -state -until for trial/paid, prooff -id -state
//     for expired/cancelled; finalizer = true on success, retried next run otherwise;
//  5. Generator Cards (cards.go): every paid brigade with a chat and no card
//     gets one link from head.pro_cards as the push pro.card, at most
//     PRO_CARDS_PER_RUN per run (0 = off);
//  6. socket keys with the partner (keys.go): goods lists of PRO brigades pulled
//     into head.brigadier_pro_keys, keys of ended brigades revoked, included
//     keys issued when the partner has an issue endpoint. Off unless
//     PRO_PRODUCT_BASIC / PRO_PRODUCT_UNLIM is set;
//  7. the ledger (invoices.go, internal/proledger): a paid month that ended
//     without a renewal gets its invoice (next subscription + the keys of the
//     month) and the push pro.invoice; renewals and first payments seen in
//     step 0 write theirs as paid. PRO_INVOICES=off disables.
//
// Nothing here touches VIP rows or free-brigade lifecycle. MOCK=true skips SSH
// and the partner (the cards step runs: it only writes the database).
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/vpngen/ministry/internal/partner"
	"github.com/vpngen/ministry/internal/pgsql"
	"github.com/vpngen/ministry/internal/prokeys"
	sshVng "github.com/vpngen/ministry/internal/ssh"
	"golang.org/x/crypto/ssh"
)

const LogTag = "ckpro"

func main() {
	cfg, err := parseArgs()
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: Can't parse args: %s\n", LogTag, err)
		os.Exit(1)
	}

	ctx := context.Background()

	db, err := pgsql.CreateDBPool(cfg.dbURL)
	if err != nil {
		log.Fatalf("%s: Can't create db pool: %s\n", LogTag, err)
	}

	var sshconf *ssh.ClientConfig
	if !cfg.mock {
		sshconf, err = sshVng.CreateSSHConfig(cfg.sshKeyFilename, sshkeyRemoteUsername, sshVng.SSHDefaultTimeOut)
		if err != nil {
			log.Fatalf("%s: Can't create ssh configs: %s\n", LogTag, err)
		}
	}

	now := time.Now().UTC()

	if err := expireTrials(ctx, db, now, cfg.silent); err != nil {
		log.Fatalf("%s: Can't expire trials: %s\n", LogTag, err)
	}

	if err := expirePaid(ctx, db, now, cfg.graceDays, cfg.silent); err != nil {
		log.Fatalf("%s: Can't expire paid periods: %s\n", LogTag, err)
	}

	if err := queueReminders(ctx, db, now, cfg.silent); err != nil {
		log.Fatalf("%s: Can't queue reminders: %s\n", LogTag, err)
	}

	// step 0: payments seen in the partner's feed become paid before the
	// node step, so the switch reaches the node in the same run
	var client *partner.Client

	if !cfg.mock && cfg.partner.Enabled() {
		client, err = partner.New(cfg.partner, nil)
		if err != nil {
			log.Fatalf("%s: Can't create partner client: %s\n", LogTag, err)
		}

		if err := applyBilling(ctx, db, client, cfg, now); err != nil {
			log.Fatalf("%s: %s\n", LogTag, err)
		}
	}

	if err := applyToNodes(ctx, db, sshconf, cfg.mock, cfg.silent); err != nil {
		log.Fatalf("%s: Can't apply to nodes: %s\n", LogTag, err)
	}

	if err := giveCards(ctx, db, now, cfg); err != nil {
		log.Fatalf("%s: Can't give cards: %s\n", LogTag, err)
	}

	if cfg.invoices {
		if err := issueInvoices(ctx, db, now, cfg.prices, cfg.silent); err != nil {
			log.Fatalf("%s: Can't issue invoices: %s\n", LogTag, err)
		}
	}

	if client == nil {
		return
	}

	if err := runKeys(ctx, db, client, now, cfg); err != nil {
		log.Fatalf("%s: Can't sync keys: %s\n", LogTag, err)
	}
}

// runKeys is step 6 (keys.go); a database error stops the run, partner
// errors are logged inside.
func runKeys(ctx context.Context, db *pgxpool.Pool, p prokeys.Partner, now time.Time, cfg config) error {
	if err := syncKeys(ctx, db, p, now, cfg.keysSyncEvery, cfg.partnerMax, cfg.silent); err != nil {
		return err
	}

	if err := revokeEndedKeys(ctx, db, p, now, cfg.keysRevokeDelay, cfg.partnerMax, cfg.silent); err != nil {
		return err
	}

	return issueIncludedKeys(ctx, db, p, cfg.includedKeys, cfg.includedKind, cfg.partnerMax, cfg.silent)
}
