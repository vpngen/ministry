package main

import (
	"testing"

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
