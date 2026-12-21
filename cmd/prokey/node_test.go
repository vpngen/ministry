package main

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/vpngen/ministry/internal/partner"
)

func TestReadNodeRequest(t *testing.T) {
	bid := uuid.New()

	good := `{"brigade_id":"` + bid.String() + `","kind":"UNLIM","request_id":"req-1_A"}`

	var a args
	if err := readNodeRequest(strings.NewReader(good), &a); err != nil || a.bid != bid || a.kind != partner.KindUnlim || a.request != "req-1_A" {
		t.Fatalf("good request: %+v %v", a, err)
	}

	// no request id: a fresh uuid
	a = args{}
	if err := readNodeRequest(strings.NewReader(`{"brigade_id":"`+bid.String()+`","kind":"basic"}`), &a); err != nil {
		t.Fatal(err)
	} else if _, err := uuid.Parse(a.request); err != nil {
		t.Fatalf("default request id: %q", a.request)
	}

	for name, body := range map[string]string{
		"not json":        `prokey -ch; id`,
		"unknown field":   `{"brigade_id":"` + bid.String() + `","kind":"basic","tg":"1"}`,
		"bad brigade":     `{"brigade_id":"x","kind":"basic"}`,
		"nil brigade":     `{"brigade_id":"00000000-0000-0000-0000-000000000000","kind":"basic"}`,
		"bad kind":        `{"brigade_id":"` + bid.String() + `","kind":"gold"}`,
		"bad request id":  `{"brigade_id":"` + bid.String() + `","kind":"basic","request_id":"a b;c"}`,
		"long request id": `{"brigade_id":"` + bid.String() + `","kind":"basic","request_id":"` + strings.Repeat("x", 65) + `"}`,
		"too big":         `{"brigade_id":"` + bid.String() + `","kind":"basic","request_id":"` + strings.Repeat("x", 5000) + `"}`,
	} {
		a = args{}
		if err := readNodeRequest(strings.NewReader(body), &a); err == nil {
			t.Errorf("%s: accepted %q", name, body[:min(len(body), 60)])
		}
	}
}
