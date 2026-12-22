package main

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	dcmgmt "github.com/vpngen/dc-mgmt"
	"github.com/vpngen/keydesk/keydesk"
	"github.com/vpngen/ministry"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestReadConfigs(t *testing.T) {
	t.Parallel()

	obfs := "11111111-2222-4333-8444-555555555555"

	cfg, err := readConfigs(env(map[string]string{"OBFS_UUID": obfs}))
	if err != nil {
		t.Fatalf("defaults: %s", err)
	}

	if cfg.trialDays != 14 || cfg.floor != 100 || cfg.closed || cfg.realmID != uuid.Nil || cfg.schema != "head" {
		t.Fatalf("defaults: %+v", cfg)
	}

	cfg, err = readConfigs(env(map[string]string{
		"OBFS_UUID": obfs, "PRO_TRIAL_DAYS": "7", "PRO_NEW_FLOOR": "0",
		"PRO_NEW_BRIGADES_CLOSED": "true", "PRO_REALM_ID": "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
	}))
	if err != nil {
		t.Fatalf("custom: %s", err)
	}

	if cfg.trialDays != 7 || cfg.floor != 0 || !cfg.closed || cfg.realmID == uuid.Nil {
		t.Fatalf("custom: %+v", cfg)
	}

	for _, bad := range []map[string]string{
		{},
		{"OBFS_UUID": obfs, "PRO_TRIAL_DAYS": "0"},
		{"OBFS_UUID": obfs, "PRO_NEW_FLOOR": "-1"},
		{"OBFS_UUID": obfs, "PRO_REALM_ID": "nope"},
	} {
		if _, err := readConfigs(env(bad)); err == nil {
			t.Fatalf("readConfigs(%v): want an error", bad)
		}
	}
}

func TestAboveFloor(t *testing.T) {
	t.Parallel()

	cases := []struct {
		free, floor int
		want        bool
	}{
		{101, 100, true}, {100, 100, false}, {0, 100, false}, {1, 0, true}, {0, 0, false},
	}

	for _, c := range cases {
		if got := aboveFloor(c.free, c.floor); got != c.want {
			t.Fatalf("aboveFloor(%d, %d) = %v, want %v", c.free, c.floor, got, c.want)
		}
	}
}

// The bot decodes the success answer into the createbrigade shape plus "pro";
// the fields of the embedded structs must stay flat.
func TestAnswerJSON(t *testing.T) {
	t.Parallel()

	answ := answer{
		Answer: ministry.Answer{
			Answer: dcmgmt.Answer{Answer: keydesk.Answer{Code: http.StatusCreated, Status: keydesk.AnswerStatusSuccess}, FreeSlots: 3},
			Name:   "Весёлый Эйнштейн",
			Mnemo:  "раз два три четыре пять шесть",
		},
		Pro: &proInfo{BrigadeID: "00000000-0000-4000-8000-000000000002", State: stateTrial, Until: "2027-01-05T10:00:00Z", Days: 14},
	}

	payload, err := json.Marshal(answ)
	if err != nil {
		t.Fatal(err)
	}

	var got map[string]any
	if err := json.Unmarshal(payload, &got); err != nil {
		t.Fatal(err)
	}

	if got["code"] != float64(201) || got["status"] != "success" || got["name"] != "Весёлый Эйнштейн" {
		t.Fatalf("flat fields: %s", payload)
	}

	pro, ok := got["pro"].(map[string]any)
	if !ok || pro["state"] != "trial" || pro["days"] != float64(14) {
		t.Fatalf("pro object: %s", payload)
	}

	e := errAnswer(http.StatusConflict, statusHasBrigade, "owns one")
	if e.Code != 409 || e.Status != statusHasBrigade || e.Pro != nil {
		t.Fatalf("errAnswer: %+v", e)
	}
}

func TestObfuscateRoundTrip(t *testing.T) {
	t.Parallel()

	key := uuid.MustParse("11111111-2222-4333-8444-555555555555")
	id := uuid.New()

	if back := obfuscate(obfuscate(id, key), key); back != id {
		t.Fatalf("round trip: %s -> %s", id, back)
	}
}
