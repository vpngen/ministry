package main

import (
	"testing"
	"time"
)

func TestDecide(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	day := 24 * time.Hour

	tests := []struct {
		name     string
		rec      proRecord
		vip      bool
		other    time.Time
		wantCode int
		wantSt   string
		wantDays int
		wantVIP  bool
	}{
		{"fresh brigade gets a trial", proRecord{}, false, time.Time{}, 200, statusTrial, 14, false},
		{"fresh VIP brigade gets a paid month", proRecord{}, true, time.Time{}, 200, statusPaid, 31, true},
		{"running trial", proRecord{Exists: true, State: stateTrial, TrialUntil: now.Add(3 * day)}, false, time.Time{}, 409, statusAlreadyActive, 0, false},
		{"running paid period", proRecord{Exists: true, State: statePaid, PaidUntil: now.Add(20 * day)}, false, time.Time{}, 409, statusAlreadyActive, 0, false},
		{"open-ended paid (manual proon)", proRecord{Exists: true, State: statePaid}, false, time.Time{}, 409, statusAlreadyActive, 0, false},
		{"expired trial, free period used", proRecord{Exists: true, State: stateExpired, TrialUntil: now.Add(-day), TrialUsedAt: now.Add(-15 * day)}, false, time.Time{}, 422, statusTrialUsed, 0, false},
		{"VIP brigade whose earlier PRO ended gets paid again", proRecord{Exists: true, State: stateExpired, TrialUsedAt: now.Add(-40 * day)}, true, time.Time{}, 200, statusPaid, 31, true},
		{"cancelled manual PRO, free period never used", proRecord{Exists: true, State: stateCancelled}, false, time.Time{}, 200, statusTrial, 14, false},
		{"other brigade of the same chat runs a trial", proRecord{}, false, now.Add(5 * day), 429, statusOtherTrialActive, 0, false},
		{"other trial already over", proRecord{}, false, now.Add(-time.Hour), 200, statusTrial, 14, false},
		{"VIP path ignores other trials", proRecord{}, true, now.Add(5 * day), 200, statusPaid, 31, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := decide(now, tt.rec, tt.vip, tt.other, 14)
			if d.Code != tt.wantCode || d.Status != tt.wantSt {
				t.Fatalf("got %d %s, want %d %s", d.Code, d.Status, tt.wantCode, tt.wantSt)
			}
			if d.Days != tt.wantDays || d.VIP != tt.wantVIP {
				t.Fatalf("days/vip = %d/%v, want %d/%v", d.Days, d.VIP, tt.wantDays, tt.wantVIP)
			}
			if d.granted() && !d.Until.After(now) {
				t.Fatalf("granted without an end date: %+v", d)
			}
		})
	}
}

func TestDecideTrialLengthFollowsEnv(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	d := decide(now, proRecord{}, false, time.Time{}, 7)
	if d.Days != 7 || !d.Until.Equal(now.Add(7*24*time.Hour)) {
		t.Fatalf("7-day trial: %+v", d)
	}
}

func TestDaysUntil(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	if got := daysUntil(now, now.AddDate(0, 1, 0)); got != 31 {
		t.Fatalf("one month from 9 Dec = %d days, want 31", got)
	}
	if got := daysUntil(now, now.Add(36*time.Hour)); got != 2 {
		t.Fatalf("36 h = %d days, want 2", got)
	}
	if got := daysUntil(now, now.Add(-time.Hour)); got != 1 {
		t.Fatalf("past = %d, want 1", got)
	}
}
