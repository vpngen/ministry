package main

import (
	"encoding/base32"
	"net/netip"
	"testing"

	"github.com/google/uuid"
)

func TestRealmAnswerAndIds(t *testing.T) {
	id := uuid.New()
	b32 := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(id[:])

	a, err := parseRealmAnswer([]byte(`{"code":200,"status":"ok","requests":[{"brigade_id":"` + b32 + `","kind":"unlim","request_id":"r-1","created_at":"2026-12-21T15:00:00Z","control_ip":"10.30.5.24"}],"errors":["10.30.5.25: ssh dial: timeout"]}` + "\n"))
	if err != nil || len(a.Requests) != 1 || a.Requests[0].Kind != "unlim" || len(a.Errors) != 1 {
		t.Fatalf("parse: %+v %v", a, err)
	}

	got, err := brigadeFromBase32(a.Requests[0].BrigadeID)
	if err != nil || got != id {
		t.Fatalf("base32: %v %v", got, err)
	}

	if _, err := brigadeFromBase32("root"); err == nil {
		t.Fatal("a unix user name that is not a brigade must fail")
	}

	if _, err := parseRealmAnswer([]byte(`{"code":500,"status":"error"}`)); err == nil {
		t.Fatal("a failing realm must be an error")
	}

	if _, err := parseRealmAnswer([]byte(`not json`)); err == nil {
		t.Fatal("garbage must be an error")
	}

	// the dispatcher line carries parsed uuids only, sorted
	a1, a2 := uuid.MustParse("00000000-0000-4000-8000-000000000002"), uuid.MustParse("00000000-0000-4000-8000-000000000001")
	g := realmGroup{realmID: uuid.New(), addr: netip.MustParseAddrPort("10.0.0.1:22"), brigades: map[uuid.UUID]struct{}{a1: {}, a2: {}}}

	if cmd := realmCommand(g); cmd != "prorequests -uuid "+a2.String()+" -uuid "+a1.String() {
		t.Fatalf("command: %q", cmd)
	}
}
