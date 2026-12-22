package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"

	"time"

	"github.com/vpngen/ministry/internal/partner"
	"github.com/vpngen/ministry/internal/proledger"
	sshVng "github.com/vpngen/ministry/internal/ssh"
)

const (
	defaultDatabaseURL         = "postgresql:///vgdept"
	sshkeyRemoteUsername       = "_valera_" // realm dispatcher user, as in ckvip
	sshkeyDefaultPath          = "/etc/vgdept"
	defaultGraceDays           = 7 // PRO_STATE_TRIAL.md row 32: one week after paid_until
	defaultKeysRevokeDelayDays = 5 // Yusup 2026-12-19: days to pay after a PAID PRO ended before the socket keys go; an unpaid trial loses them at once (decision 39)

	defaultKeysSyncMinutes = 10 // PRO_KEYS_SYNC_MINUTES: how often a PRO brigade's goods list is pulled
	defaultPartnerMaxCalls = 20 // PRO_PARTNER_MAX_CALLS: brigades touched per run and step
	defaultIncludedKeys    = 3  // PRO_INCLUDED_KEYS: Basic keys issued at PRO start (2a row 24), needs PRO_ISSUE_URL

	defaultCardsPerRun   = 20 // PRO_CARDS_PER_RUN: paid brigades handed a Generator Card per run, 0 = off
	defaultCardsLowWater = 10 // PRO_CARDS_LOW_WATER: log a warning when fewer cards are free
)

var errBadConfig = errors.New("bad config")

type config struct {
	dbURL          string
	sshKeyFilename string
	mock           bool // MOCK=true: no SSH, finalizer set as if the node answered
	silent         bool
	graceDays      int

	partner         partner.Config // off unless PRO_PRODUCT_* is set
	keysSyncEvery   time.Duration
	partnerMax      int
	includedKeys    int
	includedKind    string        // PRO_INCLUDED_KIND: unlim (default, Nataliia 2026-12-19) | basic
	keysRevokeDelay time.Duration // PRO_KEYS_REVOKE_DELAY_DAYS: keys of an ended brigade are revoked this long after the end (days to pay)

	billing       bool // PRO_BILLING: feed -> paid (billing.go); default on when the partner is configured
	cardsPerRun   int  // cards.go
	cardsLowWater int

	invoices bool             // PRO_INVOICES: off disables the ledger step and the billing hooks (invoices.go)
	prices   proledger.Prices // PRO_SUBSCRIPTION_CENTS and friends, the keydesk's knobs
}

func parseArgs() (config, error) {
	silent := flag.Bool("s", false, "silent")
	flag.Parse()

	cfg := config{dbURL: os.Getenv("DB_URL"), silent: *silent, graceDays: defaultGraceDays}
	if cfg.dbURL == "" {
		cfg.dbURL = defaultDatabaseURL
	}

	cfg.mock = os.Getenv("MOCK") == "true"
	cfg.billing = strings.ToLower(strings.TrimSpace(os.Getenv("PRO_BILLING"))) != "off"
	cfg.invoices = strings.ToLower(strings.TrimSpace(os.Getenv("PRO_INVOICES"))) != "off"

	prices, err := proledger.PricesFromEnv(os.Getenv)
	if err != nil {
		return cfg, fmt.Errorf("prices: %w", err)
	}

	cfg.prices = prices

	if v := strings.TrimSpace(os.Getenv("PRO_GRACE_DAYS")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return cfg, fmt.Errorf("PRO_GRACE_DAYS %q: %w", v, errBadConfig)
		}

		cfg.graceDays = n
	}

	cfg.keysSyncEvery = time.Duration(defaultKeysSyncMinutes) * time.Minute
	cfg.partnerMax = defaultPartnerMaxCalls
	cfg.includedKeys = defaultIncludedKeys
	cfg.includedKind = partner.KindUnlim
	cfg.keysRevokeDelay = time.Duration(defaultKeysRevokeDelayDays) * 24 * time.Hour

	if v := strings.TrimSpace(os.Getenv("PRO_KEYS_REVOKE_DELAY_DAYS")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return cfg, fmt.Errorf("PRO_KEYS_REVOKE_DELAY_DAYS %q: %w", v, errBadConfig)
		}

		cfg.keysRevokeDelay = time.Duration(n) * 24 * time.Hour
	}

	if v := strings.ToLower(strings.TrimSpace(os.Getenv("PRO_INCLUDED_KIND"))); v != "" {
		if v != partner.KindBasic && v != partner.KindUnlim {
			return cfg, fmt.Errorf("PRO_INCLUDED_KIND %q: want basic or unlim", v)
		}

		cfg.includedKind = v
	}
	cfg.cardsPerRun = defaultCardsPerRun
	cfg.cardsLowWater = defaultCardsLowWater

	for _, k := range []struct {
		env string
		dst *int
		min int
	}{
		{"PRO_KEYS_SYNC_MINUTES", nil, 1},
		{"PRO_PARTNER_MAX_CALLS", &cfg.partnerMax, 1},
		{"PRO_INCLUDED_KEYS", &cfg.includedKeys, 0},
		{"PRO_CARDS_PER_RUN", &cfg.cardsPerRun, 0},
		{"PRO_CARDS_LOW_WATER", &cfg.cardsLowWater, 0},
	} {
		v := strings.TrimSpace(os.Getenv(k.env))
		if v == "" {
			continue
		}

		n, err := strconv.Atoi(v)
		if err != nil || n < k.min {
			return cfg, fmt.Errorf("%s %q: %w", k.env, v, errBadConfig)
		}

		if k.dst == nil {
			cfg.keysSyncEvery = time.Duration(n) * time.Minute
		} else {
			*k.dst = n
		}
	}

	pc, err := partner.ConfigFromEnv()
	if err != nil {
		return cfg, fmt.Errorf("partner: %w", err)
	}

	cfg.partner = pc

	if !cfg.mock {
		fn, err := sshVng.LookupForSSHKeyfile(os.Getenv("SSH_KEY"), sshkeyDefaultPath)
		if err != nil {
			return cfg, fmt.Errorf("lookup for ssh key: %w", err)
		}

		cfg.sshKeyFilename = fn
	}

	return cfg, nil
}
