package billinguser

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vpngen/ministry/internal/partner"
)

// TEST_DB_URL=postgres://postgres@127.0.0.1:54329/vgdept go test ./internal/billinguser
// (schema with patch 031).
func testDB(t *testing.T) (*pgxpool.Pool, uuid.UUID) {
	t.Helper()

	url := os.Getenv("TEST_DB_URL")
	if url == "" {
		t.Skip("TEST_DB_URL not set")
	}

	ctx := context.Background()

	db, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatalf("connect: %s", err)
	}

	id := uuid.New()
	if _, err := db.Exec(ctx, "INSERT INTO head.brigadiers_ids (brigade_id, created_at) VALUES ($1, NOW() AT TIME ZONE 'UTC')", id); err != nil {
		t.Fatalf("fixture: %s", err)
	}

	t.Cleanup(func() {
		db.Exec(ctx, "DELETE FROM head.brigadier_billing_users WHERE brigade_id = $1", id)
		db.Exec(ctx, "DELETE FROM head.brigadiers_ids WHERE brigade_id = $1", id)
		db.Close()
	})

	return db, id
}

type fakeLookup struct {
	users map[string]uuid.UUID
	err   error
	calls int
}

func (f *fakeLookup) LookupUser(_ context.Context, telegramID string) (*partner.AdminUser, error) {
	f.calls++

	if f.err != nil {
		return nil, f.err
	}

	u, ok := f.users[telegramID]
	if !ok {
		return nil, partner.ErrNoBillingUser
	}

	return &partner.AdminUser{UserID: u, TelegramID: telegramID, DBID: 7}, nil
}

func TestBindings(t *testing.T) {
	db, id := testDB(t)
	ctx := context.Background()
	cfg := partner.Config{ObfsUUID: uuid.MustParse("0123456789ab0cde0f00112233445566")}
	own := cfg.UserID(id)
	other := uuid.New()

	// default: the brigade's own id both ways
	if u, bound, err := UserOf(ctx, db, cfg, id); err != nil || bound || u != own {
		t.Fatalf("default user: %s %v %v", u, bound, err)
	}

	if b, bound, err := BrigadeOf(ctx, db, cfg, own); err != nil || bound || b != id {
		t.Fatalf("default brigade: %s %v %v", b, bound, err)
	}

	// bound to another user
	if wrote, err := Bind(ctx, db, cfg, id, other, SourceHand); err != nil || !wrote {
		t.Fatalf("bind: %v %v", wrote, err)
	}

	if u, bound, err := UserOf(ctx, db, cfg, id); err != nil || !bound || u != other {
		t.Fatalf("bound user: %s %v %v", u, bound, err)
	}

	if b, bound, err := BrigadeOf(ctx, db, cfg, other); err != nil || !bound || b != id {
		t.Fatalf("bound brigade: %s %v %v", b, bound, err)
	}

	// binding to the own id is an unbind
	if wrote, err := Bind(ctx, db, cfg, id, own, SourceHand); err != nil || wrote {
		t.Fatalf("bind to own: %v %v", wrote, err)
	}

	if _, bound, _ := UserOf(ctx, db, cfg, id); bound {
		t.Fatal("still bound after binding to the own id")
	}
}

func TestResolve(t *testing.T) {
	db, id := testDB(t)
	ctx := context.Background()
	cfg := partner.Config{ObfsUUID: uuid.MustParse("0123456789ab0cde0f00112233445566")}
	own := cfg.UserID(id)
	holder := uuid.New()

	// nobody holds the Telegram id: own id, not at the partner yet
	lk := &fakeLookup{users: map[string]uuid.UUID{}}
	r, err := Resolve(ctx, db, cfg, lk, id, "111", SourceReserve)
	if err != nil || r.User != own || r.Bound || r.Learned || r.Exists {
		t.Fatalf("nobody: %+v %v", r, err)
	}

	// the own id holds it: default, exists
	lk.users["111"] = own
	if r, err = Resolve(ctx, db, cfg, lk, id, "111", SourceReserve); err != nil || r.User != own || r.Bound || !r.Exists {
		t.Fatalf("own: %+v %v", r, err)
	}

	// another user holds it: bound and written
	lk.users["111"] = holder
	if r, err = Resolve(ctx, db, cfg, lk, id, "111", SourceReserve); err != nil || r.User != holder || !r.Bound || !r.Learned || !r.Exists {
		t.Fatalf("holder: %+v %v", r, err)
	}

	var src string
	if err := db.QueryRow(ctx, "SELECT source FROM head.brigadier_billing_users WHERE brigade_id = $1", id).Scan(&src); err != nil || src != SourceReserve {
		t.Fatalf("row: %q %v", src, err)
	}

	// a recorded binding wins without asking the partner
	calls := lk.calls
	if r, err = Resolve(ctx, db, cfg, lk, id, "111", SourceReserve); err != nil || r.User != holder || !r.Bound || r.Learned || lk.calls != calls {
		t.Fatalf("recorded: %+v %v calls %d", r, err, lk.calls-calls)
	}

	// a partner failure is reported, the default is still returned
	if err := Unbind(ctx, db, id); err != nil {
		t.Fatal(err)
	}

	lk.err = errors.New("boom")
	if r, err = Resolve(ctx, db, cfg, lk, id, "111", SourceReserve); err == nil || r.User != own {
		t.Fatalf("partner failure: %+v %v", r, err)
	}
}
