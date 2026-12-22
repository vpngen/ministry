package proledger

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func day(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

func TestPricesFromEnv(t *testing.T) {
	t.Parallel()

	p, err := PricesFromEnv(func(string) string { return "" })
	if err != nil || p != DefaultPrices() {
		t.Fatalf("defaults: %+v %v", p, err)
	}

	env := map[string]string{"PRO_SUBSCRIPTION_CENTS": "2500", "PRO_EXTRA_UNLIM_CENTS": "450", "PRO_INCLUDED_KEYS": "2", "PRO_INCLUDED_KIND": "Basic"}

	p, err = PricesFromEnv(func(k string) string { return env[k] })
	if err != nil || p.SubscriptionCents != 2500 || p.ExtraUnlimCents != 450 || p.IncludedKeys != 2 || p.IncludedKind != KindBasic || p.FirstMonthCents != 1000 {
		t.Fatalf("custom: %+v %v", p, err)
	}

	for _, bad := range []map[string]string{{"PRO_EXTRA_BASIC_CENTS": "-1"}, {"PRO_INCLUDED_KEYS": "x"}, {"PRO_INCLUDED_KIND": "gold"}} {
		if _, err := PricesFromEnv(func(k string) string { return bad[k] }); err == nil {
			t.Fatalf("%v accepted", bad)
		}
	}
}

// The month 10.12 -> 10.01 has 31 days. Three Unlim included (issued on the
// 5th), one extra Unlim issued on the 15th, one extra Basic switched off on
// the 18th after being issued on the 12th, one Basic issued after the period.
func TestCompute(t *testing.T) {
	t.Parallel()

	prices := DefaultPrices()
	brigade := uuid.New()
	from, to := day(2026, 12, 10), day(2027, 1, 10)

	keys := []KeyRow{
		{KeyID: 6, GoodID: "g6", Kind: KindBasic, IssuedAt: day(2027, 1, 12)},
		{KeyID: 5, GoodID: "g5", Kind: KindBasic, IssuedAt: day(2026, 12, 12), RevokedAt: day(2026, 12, 18)},
		{KeyID: 4, GoodID: "g4", Kind: KindUnlim, IssuedAt: day(2026, 12, 15)},
		{KeyID: 1, GoodID: "g1", Kind: KindUnlim, IssuedAt: day(2026, 12, 5)},
		{KeyID: 2, GoodID: "g2", Kind: KindUnlim, IssuedAt: day(2026, 12, 5)},
		{KeyID: 3, GoodID: "g3", Kind: KindUnlim, IssuedAt: day(2026, 12, 5)},
	}

	inv := Compute(brigade, KindPeriod, from, to, prices.SubscriptionCents, VariantMonth, keys, prices, false)

	if inv.Kind != KindPeriod || inv.SubscriptionCents != 2000 || inv.Keys != 2 || len(inv.Lines) != 3 {
		t.Fatalf("invoice: %+v", inv)
	}

	if inv.Lines[0].Kind != LineSubscription || inv.Lines[0].Variant != VariantMonth || inv.Lines[0].Cents != 2000 || inv.Lines[0].PeriodDays != 31 {
		t.Fatalf("subscription line: %+v", inv.Lines[0])
	}

	// g5: 12.12 -> 18.12 = 6 days of a 31-day month at 2 EUR: 39 cents, ended
	g5 := inv.Lines[1]
	if g5.KeyID != 5 || g5.Days != 6 || g5.Cents != 39 || g5.EndedAt != day(2026, 12, 18) || g5.StartedAt != day(2026, 12, 12) {
		t.Fatalf("g5: %+v", g5)
	}

	// g4: 15.12 -> 10.01 = 26 days at 4 EUR: 335 cents, alive
	g4 := inv.Lines[2]
	if g4.KeyID != 4 || g4.Days != 26 || g4.Cents != 335 || !g4.EndedAt.IsZero() {
		t.Fatalf("g4: %+v", g4)
	}

	if inv.KeysCents != 374 || inv.TotalCents != 2374 {
		t.Fatalf("totals: keys %d total %d", inv.KeysCents, inv.TotalCents)
	}

	// a trial period: the keys cost nothing, the lines stay
	free := Compute(brigade, KindStart, from, to, prices.FirstMonthCents, VariantFirstMonth, keys, prices, true)
	if free.TotalCents != 1000 || free.KeysCents != 0 || free.Keys != 2 || free.Lines[1].Cents != 0 {
		t.Fatalf("free: %+v", free)
	}

	// a key that lived the whole month costs exactly the month
	whole := Compute(brigade, KindPeriod, from, to, 2000, VariantMonth, []KeyRow{{KeyID: 9, Kind: KindBasic, IssuedAt: day(2026, 11, 1)}},
		Prices{IncludedKeys: 0, ExtraBasicCents: 200, ExtraUnlimCents: 400, IncludedKind: KindUnlim}, false)
	if whole.Keys != 1 || whole.Lines[1].Days != 31 || whole.Lines[1].Cents != 200 {
		t.Fatalf("whole month: %+v", whole.Lines[1])
	}
}

func TestAmountAndVars(t *testing.T) {
	t.Parallel()

	if got := Amount(2374); got != "23,74 €" {
		t.Fatalf("Amount = %q", got)
	}

	if got := Amount(5); got != "0,05 €" {
		t.Fatalf("Amount = %q", got)
	}

	inv := Invoice{PeriodStart: day(2026, 12, 10), PeriodEnd: day(2027, 1, 10), TotalCents: 2374, Keys: 2}
	vars := PushVars(17, inv)

	if vars["amount"] != "23,74 €" || vars["keys"] != "2" || vars["period_from"] != "10.12.2026" || vars["date"] != "10.01.2027" || vars["invoice_id"] != "17" {
		t.Fatalf("vars: %v", vars)
	}
}
