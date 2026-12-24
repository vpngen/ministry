package prokeys

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/vpngen/ministry/internal/partner"
	"github.com/vpngen/ministry/internal/prokeys/prokeystest"
)

const (
	basic = "6483dac0-72a3-43b5-9e9b-85e55ed19bdb"
	unlim = "fb920f9a-c967-42dd-a452-7d7f568b4eea"
	vip   = "fafe1be0-79c8-4c1c-8351-a4c3947e5e50"
)

// TEST_DB_URL=postgres://postgres@127.0.0.1:54329/vgdept go test ./internal/prokeys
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
		for _, tbl := range []string{"brigadier_pro_keys_sync", "brigadier_pro_keys", "brigadier_pro_actions", "brigadiers_ids"} {
			db.Exec(ctx, "DELETE FROM head."+tbl+" WHERE brigade_id = $1", id)
		}

		db.Close()
	})

	return db, id
}

func active(rows []Row) (n int) {
	for _, r := range rows {
		if r.Active() {
			n++
		}
	}

	return n
}

func find(rows []Row, good string) *Row {
	for i := range rows {
		if rows[i].GoodID == good {
			return &rows[i]
		}
	}

	return nil
}

func actions(t *testing.T, db *pgxpool.Pool, id uuid.UUID) string {
	t.Helper()

	rows, err := db.Query(context.Background(), "SELECT event_info FROM head.brigadier_pro_actions WHERE brigade_id = $1 ORDER BY event_time", id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	var out []string

	for rows.Next() {
		var s string

		rows.Scan(&s)
		out = append(out, s)
	}

	return strings.Join(out, "\n")
}

func TestSyncRevokeIssue(t *testing.T) {
	db, id := testDB(t)
	ctx := context.Background()
	f := prokeystest.New(basic, unlim)
	user := f.Cfg.UserID(id)

	f.Set(user,
		f.Good(user, "g1", basic, prokeystest.Content("VPN_1", "one.example")),
		f.Good(user, "vip-sub", vip, prokeystest.Content("VPN_vip", "vip.example")),
		f.Good(user, "g3", unlim, "https://s3/g19n.html?search=garbage0"),
	)

	rep, err := Sync(ctx, db, f, id)
	if err != nil {
		t.Fatalf("sync: %s", err)
	}

	if rep.Added != 2 || rep.Updated != 0 || rep.Gone != 0 || len(rep.Ignored) != 1 || len(rep.Undecodable) != 1 || rep.Undecodable[0] != "g3" {
		t.Fatalf("first sync: %+v", rep)
	}

	g1 := find(rep.Rows, "g1")
	if g1 == nil || g1.Kind != partner.KindBasic || !strings.HasPrefix(g1.VLESS, "vless://11111111-2222-4333-8444-555555555555@one.example:443?") ||
		!strings.HasPrefix(g1.SS, "ss://") || g1.Subscription != "https://sub.example/VPN_1" || g1.Host() != "one.example" || !g1.ExpiresAt.Valid {
		t.Fatalf("g1 row: %+v", g1)
	}

	if g3 := find(rep.Rows, "g3"); g3 == nil || g3.Kind != partner.KindUnlim || g3.VLESS != "" || !strings.Contains(g3.Note, "not decoded") {
		t.Fatalf("g3 row: %+v", g3)
	}

	if find(rep.Rows, "vip-sub") != nil {
		t.Fatal("the VIP good must not be stored")
	}

	// g3 leaves the list, g1 stays
	f.Set(user, f.Good(user, "g1", basic, prokeystest.Content("VPN_1", "one.example")))

	rep, err = Sync(ctx, db, f, id)
	if err != nil || rep.Added != 0 || rep.Updated != 1 || rep.Gone != 1 || active(rep.Rows) != 1 {
		t.Fatalf("second sync: %+v %v", rep, err)
	}

	if g3 := find(rep.Rows, "g3"); g3 == nil || g3.Active() || !strings.Contains(g3.Note, "gone from the partner list") {
		t.Fatalf("g3 after gone: %+v", g3)
	}

	// g3 is listed again: back to active (a revoke that did not take is retried by ckpro)
	f.Set(user, f.Good(user, "g1", basic, prokeystest.Content("VPN_1", "one.example")), f.Good(user, "g3", unlim, prokeystest.Content("VPN_3", "three.example")))

	rep, err = Sync(ctx, db, f, id)
	if err != nil || rep.Updated != 2 || active(rep.Rows) != 2 || len(rep.Undecodable) != 0 {
		t.Fatalf("third sync: %+v %v", rep, err)
	}

	if g3 := find(rep.Rows, "g3"); g3 == nil || !g3.Active() || !strings.Contains(g3.Note, "listed again") || g3.VLESS == "" {
		t.Fatalf("g3 listed again: %+v", g3)
	}

	// revoke one key at the partner
	g1 = find(rep.Rows, "g1")

	bid, err := RevokeKey(ctx, db, f, g1.KeyID, "test", false)
	if err != nil || bid != id || len(f.Revoked) != 1 || f.Revoked[0] != "g1" {
		t.Fatalf("revoke g1: %v %v %v", bid, err, f.Revoked)
	}

	if _, err := RevokeKey(ctx, db, f, g1.KeyID, "test", false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second revoke must be not found: %v", err)
	}

	// revoke all: g3 fails first, then succeeds
	f.FailGoods["g3"] = true

	if n, err := RevokeAll(ctx, db, f, id, "ended"); err == nil || n != 0 {
		t.Fatalf("revoke all with a failure: %d %v", n, err)
	}

	rows, _ := List(ctx, db, id)
	if active(rows) != 1 {
		t.Fatalf("g3 must stay active after a failed revoke: %+v", rows)
	}

	f.FailGoods["g3"] = false

	if n, err := RevokeAll(ctx, db, f, id, "ended"); err != nil || n != 1 {
		t.Fatalf("revoke all: %d %v", n, err)
	}

	rows, _ = List(ctx, db, id)
	if active(rows) != 0 || len(f.Lists[user]) != 0 {
		t.Fatalf("after revoke all: %+v %+v", rows, f.Lists[user])
	}

	if n, err := RevokeAll(ctx, db, f, id, "again"); err != nil || n != 0 {
		t.Fatalf("revoke all on nothing: %d %v", n, err)
	}

	// issue: the partner adds a good, sync stores it
	rep, err = IssueKey(ctx, db, f, id, partner.KindUnlim, "req-1")
	if err != nil || rep.Added != 1 || active(rep.Rows) != 1 || len(f.Issued) != 1 || !strings.HasSuffix(f.Issued[0], "|"+unlim+"|req-1") {
		t.Fatalf("issue: %+v %v %v", rep, err, f.Issued)
	}

	if r := find(rep.Rows, "issued-1"); r == nil || r.Kind != partner.KindUnlim || r.Host() != "issued-1.example" {
		t.Fatalf("issued row: %+v", r)
	}

	// the cap: one active key already, cap 1 -> refused, nothing asked from the partner
	f.Cfg.MaxActiveKeys = 1

	if _, err := IssueKey(ctx, db, f, id, partner.KindBasic, "req-cap"); !errors.Is(err, ErrKeyLimit) || len(f.Issued) != 1 {
		t.Fatalf("cap: %v %v", err, f.Issued)
	}

	f.Cfg.MaxActiveKeys = partner.DefaultMaxActiveKeys

	// no issue endpoint
	f.Cfg.IssueURL = ""

	if _, err := IssueKey(ctx, db, f, id, partner.KindBasic, "req-2"); !errors.Is(err, partner.ErrNoIssueEndpoint) {
		t.Fatalf("issue without endpoint: %v", err)
	}

	if _, err := IssueKey(ctx, db, f, id, "gold", "req-3"); err == nil {
		t.Fatal("unknown kind must fail")
	}

	log := actions(t, db, id)

	for _, want := range []string{"listed by the partner, good g1", "gone from the partner list", "revoked at the partner: test", "revoked at the partner: ended", "issued at the partner (product " + unlim} {
		if !strings.Contains(log, want) {
			t.Errorf("journal lacks %q:\n%s", want, log)
		}
	}
}

func TestRevokeLocalAndPartnerOff(t *testing.T) {
	db, id := testDB(t)
	ctx := context.Background()
	f := prokeystest.New(basic, unlim)
	user := f.Cfg.UserID(id)

	f.Set(user, f.Good(user, "g1", basic, prokeystest.Content("VPN_1", "one.example")))

	rep, err := Sync(ctx, db, f, id)
	if err != nil || rep.Added != 1 {
		t.Fatalf("sync: %+v %v", rep, err)
	}

	keyID := rep.Rows[0].KeyID

	if _, err := RevokeKey(ctx, db, nil, keyID, "x", false); err == nil {
		t.Fatal("a partner good needs the partner unless -local")
	}

	if _, err := RevokeKey(ctx, db, nil, keyID, "by hand", true); err != nil {
		t.Fatalf("local revoke: %v", err)
	}

	rows, _ := List(ctx, db, id)
	if active(rows) != 0 || len(f.Revoked) != 0 || !strings.Contains(rows[0].Note, "revoked: by hand") {
		t.Fatalf("local revoke rows: %+v %v", rows, f.Revoked)
	}

	// a hand-stored link (good_id '') is revoked locally even without -local
	var handID int64
	if err := db.QueryRow(ctx, "INSERT INTO head.brigadier_pro_keys (brigade_id, kind, link) VALUES ($1, 'basic', 'https://x') RETURNING key_id", id).Scan(&handID); err != nil {
		t.Fatal(err)
	}

	if _, err := RevokeKey(ctx, db, nil, handID, "", false); err != nil {
		t.Fatalf("hand link revoke: %v", err)
	}

	// a partner failure on sync leaves a note in the sync table and the rows untouched
	var note string
	if err := db.QueryRow(ctx, "SELECT note FROM head.brigadier_pro_keys_sync WHERE brigade_id = $1", id).Scan(&note); err != nil || !strings.HasPrefix(note, "ok:") {
		t.Fatalf("sync note: %q %v", note, err)
	}
}

// TestIssueKeyFor: the billing-admin style, keyed by Telegram id, with the
// request journal, the binding guard and the immediate store through the sync.
func TestIssueKeyFor(t *testing.T) {
	db, id := testDB(t)
	ctx := context.Background()
	f := prokeystest.New(basic, unlim).AdminStyle()
	user := f.Cfg.UserID(id)

	// a Telegram id whose billing user is some other brigade's, and the right one
	other := uuid.New()
	f.Users["111"] = partner.AdminUser{DBID: 23450, UserID: other, TelegramID: "111", Created: "2026-04-15 04:42:48"}
	f.Users["222"] = partner.AdminUser{DBID: 23451, UserID: user, TelegramID: "222"}

	// unknown Telegram id: nothing created
	if _, err := IssueKeyFor(ctx, db, f, id, partner.KindBasic, "r-0", "999"); !errors.Is(err, partner.ErrNoBillingUser) || len(f.Issued) != 0 {
		t.Fatalf("no billing user: %v %v", err, f.Issued)
	}

	// a Telegram id held by another billing user: the brigade has no user of
	// its own at the partner (one per person for life), so it is bound to the
	// holder and the key is made there (TestBoundBillingUser has the rest). A
	// second brigade, so the one under test stays on its own id.
	id2 := uuid.New()
	if _, err := db.Exec(ctx, "INSERT INTO head.brigadiers_ids (brigade_id, created_at) VALUES ($1, NOW() AT TIME ZONE 'UTC')", id2); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		for _, tbl := range []string{"brigadier_billing_users", "brigadier_pro_keys_sync", "brigadier_pro_keys", "brigadier_pro_actions", "brigadiers_ids"} {
			db.Exec(ctx, "DELETE FROM head."+tbl+" WHERE brigade_id = $1", id2)
		}
	})

	if out, err := IssueKeyFor(ctx, db, f, id2, partner.KindBasic, "r-1", "111"); err != nil || out.UserDB != 23450 || len(f.Issued) != 1 {
		t.Fatalf("bind to the holder: %+v %v %v", out, err, f.Issued)
	}

	var boundTo uuid.UUID
	if err := db.QueryRow(ctx, "SELECT user_id FROM head.brigadier_billing_users WHERE brigade_id = $1", id2).Scan(&boundTo); err != nil || boundTo != other {
		t.Fatalf("binding of the second brigade: %s %v", boundTo, err)
	}

	f.Issued, f.Serial = nil, 0 // the rest counts the calls and goods of the brigade under test

	// the brigade's own billing user: created, decoded, stored by the sync
	out, err := IssueKeyFor(ctx, db, f, id, partner.KindBasic, "r-2", "222")
	if err != nil || out.Key == nil || out.Key.Name != "VPN_issued-1" || out.UserDB != 23451 || !out.Stored || out.Report == nil || out.Report.Added != 1 {
		t.Fatalf("issue for: %+v %v", out, err)
	}

	if len(f.Issued) != 1 || f.Issued[0] != "222|"+basic {
		t.Fatalf("partner calls: %v", f.Issued)
	}

	rows, _ := List(ctx, db, id)
	if active(rows) != 1 || rows[0].Kind != partner.KindBasic || rows[0].GoodID != "issued-1" {
		t.Fatalf("rows: %+v", rows)
	}

	// the same request id again: refused before any partner call
	if _, err := IssueKeyFor(ctx, db, f, id, partner.KindBasic, "r-2", "222"); !errors.Is(err, ErrDuplicateRequest) || len(f.Issued) != 1 {
		t.Fatalf("duplicate request: %v %v", err, f.Issued)
	}

	// the cap counts the key just made
	f.Cfg.MaxActiveKeys = 1

	if _, err := IssueKeyFor(ctx, db, f, id, partner.KindUnlim, "r-3", "222"); !errors.Is(err, ErrKeyLimit) || len(f.Issued) != 1 {
		t.Fatalf("cap: %v %v", err, f.Issued)
	}

	f.Cfg.MaxActiveKeys = partner.DefaultMaxActiveKeys

	// api style has no IssueFor
	f.Cfg.AdminToken = ""
	f.Cfg.IssueURL = "https://fake/issue"

	if _, err := IssueKeyFor(ctx, db, f, id, partner.KindBasic, "r-4", "222"); !errors.Is(err, partner.ErrNoAdminAPI) {
		t.Fatalf("api style: %v", err)
	}

	log := actions(t, db, id)

	if !strings.Contains(log, "created via the billing admin on user db 23451 (product "+basic+", request r-2)") || strings.Contains(log, "222") && strings.Contains(log, "telegram") {
		t.Errorf("journal: %s", log)
	}
}

// The same without a Telegram id: the billing user is found by the brigade's
// user id, the Telegram id from the answer serves the create call only.
func TestIssueKeyForBrigade(t *testing.T) {
	db, id := testDB(t)
	ctx := context.Background()
	f := prokeystest.New(basic, unlim).AdminStyle()
	user := f.Cfg.UserID(id)

	// never reserved: nothing created
	if _, err := IssueKeyForBrigade(ctx, db, f, id, partner.KindBasic, "b-0"); !errors.Is(err, partner.ErrNoBillingUser) || len(f.Issued) != 0 {
		t.Fatalf("no billing user: %v %v", err, f.Issued)
	}

	// an e-mail-only billing user: the admin API has nothing to create by
	f.Users["mail"] = partner.AdminUser{DBID: 23460, UserID: user, Email: "x@example.com"}

	if _, err := IssueKeyForBrigade(ctx, db, f, id, partner.KindBasic, "b-1"); !errors.Is(err, partner.ErrNoTelegramID) || len(f.Issued) != 0 {
		t.Fatalf("no telegram id: %v %v", err, f.Issued)
	}

	delete(f.Users, "mail")
	f.Users["333"] = partner.AdminUser{DBID: 23461, UserID: user, TelegramID: "333"}

	out, err := IssueKeyForBrigade(ctx, db, f, id, partner.KindUnlim, "b-2")
	if err != nil || out.Key == nil || out.UserDB != 23461 || !out.Stored || out.Report == nil || out.Report.Added != 1 {
		t.Fatalf("issue for brigade: %+v %v", out, err)
	}

	if len(f.Issued) != 1 || f.Issued[0] != "333|"+unlim {
		t.Fatalf("partner calls: %v", f.Issued)
	}

	// the included set the same way: one key is there, two more, once
	rep, err := IssueIncludedForBrigade(ctx, db, f, id, partner.KindUnlim, 3)
	if err != nil || !rep.Complete || rep.Issued != 2 || rep.Had != 1 {
		t.Fatalf("included: %+v %v", rep, err)
	}

	if rep, err := IssueIncludedForBrigade(ctx, db, f, id, partner.KindUnlim, 3); err != nil || !rep.Before || len(f.Issued) != 3 {
		t.Fatalf("included twice: %+v %v %v", rep, err, f.Issued)
	}

	if log := actions(t, db, id); strings.Contains(log, "333") && strings.Contains(log, "telegram") {
		t.Errorf("journal must not carry the Telegram id: %s", log)
	}
}

// A brigade bound to another billing user (billinguser, patch 031) syncs that
// user's goods; a key issue by Telegram id binds an unbound brigade to the
// user that holds the Telegram id instead of refusing.
func TestBoundBillingUser(t *testing.T) {
	db, id := testDB(t)
	ctx := context.Background()
	f := prokeystest.New(basic, unlim).AdminStyle()
	holder := uuid.New() // the person's first-ever billing user, not this brigade's id

	t.Cleanup(func() { db.Exec(ctx, "DELETE FROM head.brigadier_billing_users WHERE brigade_id = $1", id) })

	// the partner: the Telegram id lives on the holder, which has one Unlim good
	f.Users["4242"] = partner.AdminUser{DBID: 9, UserID: holder, TelegramID: "4242", Created: "2026-09-01"}
	f.Set(holder, f.Good(holder, "h1", unlim, prokeystest.Content("VPN_h1", "h1.example")))

	// unbound: the sync looks at the brigade's own user and sees nothing
	rep, err := Sync(ctx, db, f, id)
	if err != nil || len(rep.Rows) != 0 {
		t.Fatalf("sync unbound: %d rows, %v", len(rep.Rows), err)
	}

	// a key by Telegram id: binds and issues on the holder
	out, err := IssueKeyFor(ctx, db, f, id, "basic", "req-bound-1", "4242")
	if err != nil {
		t.Fatalf("issue by telegram: %v", err)
	}

	if out.UserDB != 9 {
		t.Fatalf("issued on user db %d", out.UserDB)
	}

	var boundTo uuid.UUID
	if err := db.QueryRow(ctx, "SELECT user_id FROM head.brigadier_billing_users WHERE brigade_id = $1", id).Scan(&boundTo); err != nil || boundTo != holder {
		t.Fatalf("binding: %s %v", boundTo, err)
	}

	// bound: the sync lists the holder's goods (the old Unlim and the new Basic)
	rep, err = Sync(ctx, db, f, id)
	if err != nil || active(rep.Rows) != 2 {
		t.Fatalf("sync bound: %d active, %v", active(rep.Rows), err)
	}

	// and the brigade-id path resolves the same user
	if _, err := IssueKeyForBrigade(ctx, db, f, id, "unlim", "req-bound-2"); err != nil {
		t.Fatalf("issue by brigade: %v", err)
	}

	if rep, err = Sync(ctx, db, f, id); err != nil || active(rep.Rows) != 3 {
		t.Fatalf("sync after: %d active, %v", active(rep.Rows), err)
	}

	// the Telegram id moved to yet another user at the partner: refused, by hand
	f.Users["4242"] = partner.AdminUser{DBID: 10, UserID: uuid.New(), TelegramID: "4242"}
	if _, err := IssueKeyFor(ctx, db, f, id, "basic", "req-bound-3", "4242"); !errors.Is(err, partner.ErrBillingUserMismatch) {
		t.Fatalf("moved Telegram id: %v", err)
	}
}
