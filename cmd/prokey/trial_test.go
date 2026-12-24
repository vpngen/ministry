package main

import (
	"testing"
	"time"

	"github.com/vpngen/ministry/internal/partner"
)

// The trial cap counts keys beyond the included set, per kind.
func TestTrialLimit(t *testing.T) {
	cfg := config{included: 3, includedKind: partner.KindUnlim, trialMaxBasic: 20, trialMaxUnlim: 5}

	for _, tc := range []struct {
		kind       string
		active     int
		extra, max int
	}{
		{partner.KindBasic, 0, 0, 20},
		{partner.KindBasic, 20, 20, 20},
		{partner.KindUnlim, 0, 0, 5}, // the included three are not there yet
		{partner.KindUnlim, 3, 0, 5}, // the included three only
		{partner.KindUnlim, 8, 5, 5}, // at the cap
		{partner.KindUnlim, 24, 21, 5},
	} {
		extra, max := trialLimit(cfg, tc.kind, tc.active)
		if extra != tc.extra || max != tc.max {
			t.Errorf("%s %d: extra %d max %d, want %d %d", tc.kind, tc.active, extra, max, tc.extra, tc.max)
		}
	}

	// included kind basic: the Basic count is what gets reduced
	cfg.includedKind = partner.KindBasic
	if extra, _ := trialLimit(cfg, partner.KindBasic, 4); extra != 1 {
		t.Errorf("basic included: extra %d", extra)
	}

	if extra, _ := trialLimit(cfg, partner.KindUnlim, 4); extra != 4 {
		t.Errorf("unlim not included: extra %d", extra)
	}
}

// The paid cap counts every key of the kind, the included set too (2026-12-24).
func TestPaidLimit(t *testing.T) {
	cfg := config{included: 3, includedKind: partner.KindUnlim, paidMaxBasic: 200, paidMaxUnlim: 150}

	if n := paidLimit(cfg, partner.KindBasic); n != 200 {
		t.Errorf("basic: %d", n)
	}

	if n := paidLimit(cfg, partner.KindUnlim); n != 150 {
		t.Errorf("unlim: %d", n)
	}
}

// The defaults: no request rate limits, 200 keys of a kind for a paid brigade,
// 20 extra per kind in trial, 300 requests per node and hour as the backstop.
func TestReadConfigsDefaults(t *testing.T) {
	t.Setenv("OBFS_UUID", "0f3b8c6e-6d6b-4b1a-9f1e-1b2c3d4e5f60")

	for _, k := range []string{"PRO_KEY_ISSUE_MINUTES", "PRO_KEY_ISSUES_PER_DAY", "PRO_KEY_REALM_PER_HOUR", "PRO_TRIAL_MAX_BASIC", "PRO_TRIAL_MAX_UNLIM", "PRO_PAID_MAX_BASIC", "PRO_PAID_MAX_UNLIM"} {
		t.Setenv(k, "")
	}

	cfg, err := readConfigs()
	if err != nil {
		t.Fatal(err)
	}

	if cfg.issueEvery != 0 || cfg.issuesPerDay != 0 || cfg.realmPerHour != 300 || cfg.trialMaxBasic != 20 || cfg.trialMaxUnlim != 20 || cfg.paidMaxBasic != 200 || cfg.paidMaxUnlim != 200 {
		t.Errorf("defaults: %+v", cfg)
	}

	// 0 turns a knob off, a value turns the rate limits back on
	t.Setenv("PRO_KEY_ISSUES_PER_DAY", "0")
	t.Setenv("PRO_KEY_ISSUE_MINUTES", "1")
	t.Setenv("PRO_PAID_MAX_UNLIM", "50")

	if cfg, err = readConfigs(); err != nil || cfg.issuesPerDay != 0 || cfg.issueEvery != time.Minute || cfg.paidMaxUnlim != 50 {
		t.Errorf("env: %+v %v", cfg, err)
	}

	t.Setenv("PRO_PAID_MAX_BASIC", "-1")

	if _, err := readConfigs(); err == nil {
		t.Error("negative cap accepted")
	}
}
