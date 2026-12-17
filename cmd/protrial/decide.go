package main

import (
	"fmt"
	"time"
)

// PRO states as stored in head.brigadier_pro.state.
const (
	stateNone      = "none"
	stateTrial     = "trial"
	statePaid      = "paid"
	stateExpired   = "expired"
	stateCancelled = "cancelled"
)

// proRecord is the brigade's current head.brigadier_pro row (Exists false = no row).
// Zero times mean NULL.
type proRecord struct {
	Exists      bool
	State       string
	TrialUntil  time.Time
	PaidUntil   time.Time
	TrialUsedAt time.Time
}

// decision is what protrial answers and, for 200, what it writes.
type decision struct {
	Code    int
	Status  string
	Message string
	State   string    // new or current PRO state
	Until   time.Time // end of the period (zero = none / open-ended)
	Days    int       // length of the granted period in days (200 only)
	VIP     bool      // the VIP path: paid PRO from day one, first invoice in a month
}

func (d decision) granted() bool { return d.Code == 200 }

// active reports whether the brigade is PRO right now.
func (r proRecord) active(now time.Time) bool {
	if !r.Exists {
		return false
	}

	switch r.State {
	case stateTrial:
		return r.TrialUntil.After(now)
	case statePaid:
		return r.PaidUntil.IsZero() || r.PaidUntil.After(now)
	default:
		return false
	}
}

// decide applies the rules of PRO_STATE_TRIAL.md (2026-11-23, 2026-12-01,
// 2026-12-17):
//   - a brigade that is PRO already gets 409 with its state and end;
//   - an active VIP brigade becomes paid PRO at once: the paid period starts
//     today and the first invoice comes in a month (no trial, no free month,
//     Yusup 2026-12-17), whatever its trial history;
//   - every other brigade gets its free trial once;
//   - a Telegram id may run one trial at a time (otherTrialUntil = end of the
//     trial it runs on another brigade, zero when none);
//   - otherwise a trial of trialDays starts now.
func decide(now time.Time, rec proRecord, vipActive bool, otherTrialUntil time.Time, trialDays int) decision {
	if rec.active(now) {
		d := decision{Code: 409, Status: statusAlreadyActive, State: rec.State, Message: "brigade is PRO already"}
		switch rec.State {
		case stateTrial:
			d.Until = rec.TrialUntil
		case statePaid:
			d.Until = rec.PaidUntil
		}

		return d
	}

	if vipActive {
		until := now.AddDate(0, 1, 0)

		return decision{Code: 200, Status: statusPaid, State: statePaid, Until: until, Days: daysUntil(now, until), VIP: true}
	}

	if !rec.TrialUsedAt.IsZero() {
		return decision{Code: 422, Status: statusTrialUsed, State: rec.State,
			Message: fmt.Sprintf("free period already used on %s", rec.TrialUsedAt.UTC().Format("2006-01-02"))}
	}

	if !otherTrialUntil.IsZero() && otherTrialUntil.After(now) {
		return decision{Code: 429, Status: statusOtherTrialActive, State: rec.State, Until: otherTrialUntil,
			Message: "another brigade of this Telegram id runs a trial"}
	}

	until := now.Add(time.Duration(trialDays) * 24 * time.Hour)

	return decision{Code: 200, Status: statusTrial, State: stateTrial, Until: until, Days: trialDays}
}

// daysUntil - whole days from now to until, rounded up, never below 1.
func daysUntil(now, until time.Time) int {
	d := until.Sub(now)
	if d <= 0 {
		return 1
	}

	days := int(d / (24 * time.Hour))
	if d%(24*time.Hour) != 0 {
		days++
	}

	return days
}
