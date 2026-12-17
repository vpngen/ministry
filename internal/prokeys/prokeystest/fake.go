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
// fail revokes of chosen goods.
type Fake struct {
	mu sync.Mutex

	Cfg       partner.Config
	Lists     map[uuid.UUID][]partner.Good // per partner user id
	Revoked   []string
	Issued    []string // "<user>|<product>|<request>"
	FailGoods map[string]bool
	Serial    int
}

// New returns a fake with the given products and a working issue/revoke endpoint.
func New(basic, unlim string) *Fake {
	cfg := partner.Config{ProductBasic: []string{basic}, ProductUnlim: []string{unlim}, Endpoint: "fake", KeyListURL: "https://fake/",
		RevokeURL: "https://fake/revoke", IssueURL: "https://fake/issue", Issuer: "keydesk"}
	cfg.ObfsUUID = partner.MaskObfs(uuid.MustParse("d8fc0859-c1a4-4d29-94e1-4fdea70ff8b8"))

	return &Fake{Cfg: cfg, Lists: map[uuid.UUID][]partner.Good{}, FailGoods: map[string]bool{}}
}

func (f *Fake) Config() partner.Config { return f.Cfg }

// Content builds a decodable good_content link with the given name and host.
func Content(name, host string) string {
	doc := fmt.Sprintf(`{"config":{"name":%q,"version":1},"protocol0":{"id":"11111111-2222-4333-8444-555555555555","port":443,"address":%q,"shortId":"ab","publicKey":"pk","serverName":"www.example.com"},"shadowsocks":{"host":%q,"port":1234,"cipher":"chacha20-ietf-poly1305","password":"pw"},"subscription":["https://sub.example/%s"]}`, name, host, host, name)

	tok, err := socketkey.Encode([]byte(doc))
	if err != nil {
		panic(err)
	}

	return "https://s3.amazonaws.com/storage-current/g19n.html?search=" + tok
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
