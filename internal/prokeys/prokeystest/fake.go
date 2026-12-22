// Package prokeystest fakes the partner for the prokeys and ckpro tests.
package prokeystest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/vpngen/ministry/internal/partner"
	"github.com/vpngen/ministry/internal/socketkey"
)

// Fake answers Goods from its map, records Revoke and Issue calls, and can
// fail revokes of chosen goods. Users maps a Telegram id to its billing user
// for the admin-style path (LookupUser / IssueFor); AdminStyle switches the
// config to it.
type Fake struct {
	mu sync.Mutex

	Cfg       partner.Config
	Lists     map[uuid.UUID][]partner.Good // per partner user id
	FeedExtra []partner.Good               // goods of users we do not list (the feed shows everyone)
	Users     map[string]partner.AdminUser // per Telegram id
	Revoked   []string
	Issued    []string // "<user>|<product>|<request>" (api style) or "<telegram>|<product>" (admin style)
	FailGoods map[string]bool
	Serial    int
}

// New returns a fake with the given products and a working issue/revoke endpoint.
func New(basic, unlim string) *Fake {
	cfg := partner.Config{ProductBasic: []string{basic}, ProductUnlim: []string{unlim}, Endpoint: "fake", KeyListURL: "https://fake/",
		RevokeURL: "https://fake/revoke", IssueURL: "https://fake/issue", Issuer: "keydesk"}
	cfg.ObfsUUID = partner.MaskObfs(uuid.MustParse("d8fc0859-c1a4-4d29-94e1-4fdea70ff8b8"))

	return &Fake{Cfg: cfg, Lists: map[uuid.UUID][]partner.Good{}, Users: map[string]partner.AdminUser{}, FailGoods: map[string]bool{}}
}

// AdminStyle turns the fake into the billing-admin issue style (no partner_api issue).
func (f *Fake) AdminStyle() *Fake {
	f.Cfg.IssueURL = ""
	f.Cfg.AdminURL = "https://fake/api"
	f.Cfg.AdminToken = "fake-admin-password"

	return f
}

func (f *Fake) Config() partner.Config { return f.Cfg }

// Feed is every good of every user, as the partner's paid-users feed lists them.
func (f *Fake) Feed(_ context.Context) ([]partner.Good, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	var out []partner.Good

	for user, list := range f.Lists {
		for _, g := range list {
			g.UserID = user
			out = append(out, g)
		}
	}

	return append(out, f.FeedExtra...), nil, nil
}

// Doc builds the key document (JSON in clear) with the given name and host.
func Doc(name, host string) string {
	return fmt.Sprintf(`{"config":{"name":%q,"version":1},"protocol0":{"id":"11111111-2222-4333-8444-555555555555","port":443,"address":%q,"shortId":"ab","publicKey":"pk","serverName":"www.example.com"},"shadowsocks":{"host":%q,"port":1234,"cipher":"chacha20-ietf-poly1305","password":"pw"},"subscription":["https://sub.example/%s"]}`, name, host, host, name)
}

// Content builds a decodable good_content link with the given name and host.
func Content(name, host string) string {
	tok, err := socketkey.Encode([]byte(Doc(name, host)))
	if err != nil {
		panic(err)
	}

	return "https://s3.amazonaws.com/storage-current/g19n.html?search=" + tok
}

// LookupUser answers from Users; ErrNoBillingUser for an unknown Telegram id.
func (f *Fake) LookupUser(_ context.Context, telegramID string) (*partner.AdminUser, error) {
	if f.Cfg.IssueStyle() != partner.IssueStyleAdmin {
		return nil, partner.ErrNoAdminAPI
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	u, ok := f.Users[telegramID]
	if !ok {
		return nil, partner.ErrNoBillingUser
	}

	return &u, nil
}

// LookupUserByID answers from Users by the user id; ErrNoBillingUser when none.
func (f *Fake) LookupUserByID(_ context.Context, userID uuid.UUID) (*partner.AdminUser, error) {
	if f.Cfg.IssueStyle() != partner.IssueStyleAdmin {
		return nil, partner.ErrNoAdminAPI
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	for _, u := range f.Users {
		if u.UserID == userID {
			found := u

			return &found, nil
		}
	}

	return nil, partner.ErrNoBillingUser
}

// IssueFor creates a good on the Telegram id's billing user and answers the
// key document in clear, like the billing admin does (no good_id, not
// idempotent: every call makes a new good).
func (f *Fake) IssueFor(_ context.Context, telegramID, productID string) (*partner.IssuedGood, []byte, error) {
	if f.Cfg.IssueStyle() != partner.IssueStyleAdmin {
		return nil, nil, partner.ErrNoAdminAPI
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	u, ok := f.Users[telegramID]
	if !ok {
		return nil, nil, fmt.Errorf("%w: create good: HTTP 404: no such user", partner.ErrPartner)
	}

	f.Issued = append(f.Issued, telegramID+"|"+productID)
	f.Serial++

	id := fmt.Sprintf("issued-%d", f.Serial)
	doc := Doc("VPN_"+id, id+".example")
	f.Lists[u.UserID] = append(f.Lists[u.UserID], f.Good(u.UserID, id, productID, Content("VPN_"+id, id+".example")))

	return &partner.IssuedGood{UserIdentity: telegramID, Content: doc}, []byte(`{"data":{}}`), nil
}

// Set replaces the goods of a user.
func (f *Fake) Set(user uuid.UUID, goods ...partner.Good) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Lists[user] = append([]partner.Good(nil), goods...)
}

// Good is a helper for one listed good.
func (f *Fake) Good(user uuid.UUID, goodID, productID, content string) partner.Good {
	return partner.Good{UserID: user, GoodID: goodID, ProductID: productID, Content: content, Provider: "Debit",
		Expiry: time.Date(2027, 1, 6, 23, 40, 11, 0, time.UTC)}
}

func (f *Fake) Goods(_ context.Context, user uuid.UUID) ([]partner.Good, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]partner.Good(nil), f.Lists[user]...), nil, nil
}

func (f *Fake) Revoke(_ context.Context, goodID string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.FailGoods[goodID] {
		return nil, fmt.Errorf("%w: fake refuses %s", partner.ErrPartner, goodID)
	}

	f.Revoked = append(f.Revoked, goodID)

	for user, list := range f.Lists {
		kept := list[:0]

		for _, g := range list {
			if g.GoodID != goodID {
				kept = append(kept, g)
			}
		}

		f.Lists[user] = kept
	}

	return []byte(`{"result":"success"}`), nil
}

// Issue appends a new good of the product to the user's list (a repeated
// request id is a no-op, like an idempotent partner).
func (f *Fake) Issue(_ context.Context, user uuid.UUID, productID, requestID string) ([]byte, error) {
	if f.Cfg.IssueURL == "" {
		return nil, partner.ErrNoIssueEndpoint
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	call := user.String() + "|" + productID + "|" + requestID

	for _, c := range f.Issued {
		if c == call {
			return []byte(`{"result":"success","message":"already"}`), nil
		}
	}

	f.Issued = append(f.Issued, call)
	f.Serial++

	id := fmt.Sprintf("issued-%d", f.Serial)
	f.Lists[user] = append(f.Lists[user], f.Good(user, id, productID, Content("VPN_"+id, id+".example")))

	return []byte(`{"result":"success"}`), nil
}

// ErrFake marks a fake failure.
var ErrFake = errors.New("fake")
