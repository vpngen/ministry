package main

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TEST_DB_URL=postgres://postgres@127.0.0.1:54329/vgdept go test ./cmd/readpush
// (schema with patch 028: push_messages.vars).
func TestGetNotificationVars(t *testing.T) {
	url := os.Getenv("TEST_DB_URL")
	if url == "" {
		t.Skip("TEST_DB_URL not set")
	}

	ctx := context.Background()

	db, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatalf("connect: %s", err)
	}
	t.Cleanup(db.Close)

	partner, withVars, plain := uuid.New(), uuid.New(), uuid.New()

	t.Cleanup(func() {
		for _, id := range []uuid.UUID{withVars, plain} {
			for _, tbl := range []string{"push_messages", "pro_telegram_ids", "brigadier_partners", "brigadiers_ids"} {
				db.Exec(ctx, "DELETE FROM head."+tbl+" WHERE brigade_id = $1", id)
			}
		}
		db.Exec(ctx, "DELETE FROM head.partners WHERE partner_id = $1", partner)
	})

	for _, q := range []struct {
		sql  string
		args []any
	}{
		{"INSERT INTO head.partners (partner_id, partner, is_active, open_for_regs) VALUES ($1, $2, true, true)", []any{partner, "test-" + partner.String()[:8]}},
		{"INSERT INTO head.brigadiers_ids (brigade_id, created_at) VALUES ($1, NOW() AT TIME ZONE 'UTC')", []any{withVars}},
		{"INSERT INTO head.brigadiers_ids (brigade_id, created_at) VALUES ($1, NOW() AT TIME ZONE 'UTC')", []any{plain}},
		{"INSERT INTO head.brigadier_partners (brigade_id, partner_id) VALUES ($1, $2)", []any{withVars, partner}},
		{"INSERT INTO head.brigadier_partners (brigade_id, partner_id) VALUES ($1, $2)", []any{plain, partner}},
		{"INSERT INTO head.pro_telegram_ids (brigade_id, telegram_id, lang) VALUES ($1, 24537000000501, 'en')", []any{withVars}},
		{"INSERT INTO head.pro_telegram_ids (brigade_id, telegram_id, lang) VALUES ($1, 24537000000502, 'ru')", []any{plain}},
		{"INSERT INTO head.push_messages (brigade_id, event_type, vars, last_try) VALUES ($1, 'pro.card', $2, NOW() AT TIME ZONE 'UTC' - INTERVAL '10 MINUTES')",
			[]any{withVars, map[string]any{"card_url": "https://t.me/x?start=g_1", "n": 1}}},
		{"INSERT INTO head.push_messages (brigade_id, event_type, last_try) VALUES ($1, 'pro.guide', NOW() AT TIME ZONE 'UTC' - INTERVAL '5 MINUTES')", []any{plain}},
	} {
		if _, err := db.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("fixture %s: %s", q.sql[:40], err)
		}
	}

	obfs := uuid.MustParse("0d3b1b7c-7a2e-4c1a-8b2a-5a0d4a1b2c3d")

	// oldest last_try first: the card push, with its variables (non-strings dropped)
	push, err := getNotification(ctx, db, partner, obfs)
	if err != nil || push == nil {
		t.Fatalf("first: %+v, %v", push, err)
	}

	if push.EventType != "pro.card" || push.Lang != "en" || push.TelegramID != 24537000000501 {
		t.Fatalf("first push = %+v", push)
	}

	if len(push.Vars) != 1 || push.Vars["card_url"] != "https://t.me/x?start=g_1" {
		t.Fatalf("vars = %v", push.Vars)
	}

	// the plain push has none
	push, err = getNotification(ctx, db, partner, obfs)
	if err != nil || push == nil || push.EventType != "pro.guide" {
		t.Fatalf("second: %+v, %v", push, err)
	}

	if push.Vars != nil {
		t.Fatalf("plain push vars = %v, want none", push.Vars)
	}

	// both were just tried: nothing for two minutes
	if push, err := getNotification(ctx, db, partner, obfs); err != nil || push != nil {
		t.Fatalf("third: %+v, %v", push, err)
	}
}
