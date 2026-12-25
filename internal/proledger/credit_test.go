package proledger

import (
	"testing"
	"time"
)

// A VIP brigade switched on 24.12 22:18 UTC with VIP prepaid to 10.04:
// 107 days, 10 EUR per 30 days = 35,67 EUR. Nothing for a VIP that is over
// or has no date, nothing when the knob is 0.
func TestVIPCreditCents(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, time.December, 24, 22, 18, 0, 0, time.UTC)
	until := day(2027, time.April, 10)

	if got := VIPCreditDays(now, until); got != 107 {
		t.Fatalf("days: %d", got)
	}

	if got := VIPCreditCents(now, until, 1000); got != 3567 {
		t.Fatalf("cents: %d", got)
	}

	if got := VIPCreditCents(now, day(2026, time.December, 20), 1000); got != 0 {
		t.Fatalf("past vip: %d", got)
	}

	if got := VIPCreditCents(now, time.Time{}, 1000); got != 0 {
		t.Fatalf("no vip: %d", got)
	}

	if got := VIPCreditCents(now, until, 0); got != 0 {
		t.Fatalf("knob off: %d", got)
	}

	// exactly 30 days = one month
	if got := VIPCreditCents(day(2027, time.January, 1), day(2027, time.January, 31), 1000); got != 1000 {
		t.Fatalf("30 days: %d", got)
	}
}

func invoiceOf(sub, keys int64) Invoice {
	inv := Invoice{SubscriptionCents: sub, KeysCents: keys, TotalCents: sub + keys, DueCents: sub + keys}
	inv.Lines = []Line{{Kind: LineSubscription, Variant: VariantMonth, Cents: sub}}
	if keys > 0 {
		inv.Lines = append(inv.Lines, Line{Kind: LineKey, Variant: KindBasic, Cents: keys})
		inv.Keys = 1
	}

	return inv
}

// The rule of 2026-12-25: whole subscription months first, the rest of the
// balance on the key lines, never a part of the subscription.
func TestApplyCredits(t *testing.T) {
	t.Parallel()

	// 35,67 EUR covers 20 EUR + 6 EUR of keys: nothing due, 9,67 left
	inv := invoiceOf(2000, 600)
	ApplyCredits(&inv, []Credit{{CreditID: 1, Source: CreditSourceVIP, LeftCents: 3567}})

	if inv.CreditCents != 2600 || inv.DueCents != 0 || inv.CreditLeftCents != 967 || !inv.Covered() {
		t.Fatalf("covered: %+v", inv)
	}

	if len(inv.CreditUses) != 1 || inv.CreditUses[0] != (CreditUse{CreditID: 1, Cents: 2600}) {
		t.Fatalf("uses: %+v", inv.CreditUses)
	}

	last := inv.Lines[len(inv.Lines)-1]
	if last.Kind != LineCredit || last.Variant != CreditSourceVIP || last.Cents != -2600 {
		t.Fatalf("credit line: %+v", last)
	}

	// 15 EUR cannot pay a 20 EUR month: it goes on the keys (4 EUR), 20 EUR due, 11 left
	inv = invoiceOf(2000, 400)
	ApplyCredits(&inv, []Credit{{CreditID: 1, LeftCents: 1500}})

	if inv.CreditCents != 400 || inv.DueCents != 2000 || inv.CreditLeftCents != 1100 || inv.Covered() {
		t.Fatalf("keys only: %+v", inv)
	}

	// 15 EUR, no keys: nothing applied, no credit line, 20 EUR due
	inv = invoiceOf(2000, 0)
	ApplyCredits(&inv, []Credit{{CreditID: 1, LeftCents: 1500}})

	if inv.CreditCents != 0 || inv.DueCents != 2000 || inv.CreditLeftCents != 1500 || len(inv.CreditUses) != 0 || len(inv.Lines) != 1 {
		t.Fatalf("nothing applicable: %+v", inv)
	}

	// 22 EUR against 20 EUR + 8 EUR of keys: the month and 2 EUR of keys, 6 EUR due, 0 left
	inv = invoiceOf(2000, 800)
	ApplyCredits(&inv, []Credit{{CreditID: 1, LeftCents: 2200}})

	if inv.CreditCents != 2200 || inv.DueCents != 600 || inv.CreditLeftCents != 0 {
		t.Fatalf("partial keys: %+v", inv)
	}

	// two credits, oldest first: 12 EUR vip + 10 EUR manual cover a 20 EUR month: 12 + 8, 2 left on the second
	inv = invoiceOf(2000, 0)
	ApplyCredits(&inv, []Credit{{CreditID: 1, Source: CreditSourceVIP, LeftCents: 1200}, {CreditID: 2, Source: CreditSourceManual, LeftCents: 1000}})

	if inv.CreditCents != 2000 || inv.DueCents != 0 || inv.CreditLeftCents != 200 || len(inv.CreditUses) != 2 ||
		inv.CreditUses[0] != (CreditUse{CreditID: 1, Cents: 1200}) || inv.CreditUses[1] != (CreditUse{CreditID: 2, Cents: 800}) {
		t.Fatalf("two credits: %+v", inv)
	}

	// no credits: untouched
	inv = invoiceOf(2000, 300)
	ApplyCredits(&inv, nil)

	if inv.CreditCents != 0 || inv.DueCents != 2300 || len(inv.Lines) != 2 {
		t.Fatalf("no credits: %+v", inv)
	}

	// the push shows what is due, the balance and the next period end
	inv = invoiceOf(2000, 600)
	inv.PeriodStart, inv.PeriodEnd = day(2026, time.December, 25), day(2027, time.January, 25)
	ApplyCredits(&inv, []Credit{{CreditID: 1, LeftCents: 3567}})

	vars := PushVars(7, inv)
	if vars["amount"] != "0,00 €" || vars["total"] != "26,00 €" || vars["credit"] != "26,00 €" || vars["credit_left"] != "9,67 €" || vars["next_until"] != "25.02.2027" {
		t.Fatalf("vars: %v", vars)
	}
}
