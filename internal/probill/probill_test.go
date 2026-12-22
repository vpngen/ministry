package probill

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/vpngen/ministry/internal/partner"
)

func TestCollect(t *testing.T) {
	cfg := partner.Config{ProductSub: partner.DefaultProductSub}
	cfg.ObfsUUID = partner.MaskObfs(uuid.MustParse("d8fc0859-c1a4-4d29-94e1-4fdea70ff8b8"))

	now := time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC)
	brigade := uuid.New()
	user := cfg.UserID(brigade)
	other := uuid.New()

	feed := []partner.Good{
		{UserID: user, GoodID: "m1", ProductID: "C510EC38-AC7E-4557-86D7-616FC2630327", Provider: "Gatepay", Expiry: now.Add(30 * 24 * time.Hour)},
		{UserID: user, GoodID: "y1", ProductID: "f7d125ac-2d89-4af8-b094-11d819cfecf4", Provider: "Gatepay", Expiry: now.Add(365 * 24 * time.Hour)},
		{UserID: user, GoodID: "k1", ProductID: "6483dac0-72a3-43b5-9e9b-85e55ed19bdb", Provider: "Debit", Expiry: now.Add(30 * 24 * time.Hour)}, // a key, not a subscription
		{UserID: user, GoodID: "old", ProductID: "c510ec38-ac7e-4557-86d7-616fc2630327", Provider: "Gatepay", Expiry: now.Add(-time.Hour)},       // expired
		{UserID: other, GoodID: "v1", ProductID: "fafe1be0-79c8-4c1c-8351-a4c3947e5e50", Provider: "Tribute", Expiry: now.Add(time.Hour)},        // VIP
		{UserID: other, GoodID: "u1", ProductID: "8b1482a7-2999-4617-b293-02f73a7d9913", Provider: "Gatepay", Expiry: now.Add(48 * time.Hour)},   // Upgrade month
	}

	claims := Collect(feed, cfg, now)
	if len(claims) != 2 {
		t.Fatalf("claims: %+v", claims)
	}

	var mine *Claim
	for i := range claims {
		if claims[i].Brigade == brigade {
			mine = &claims[i]
		}
	}

	if mine == nil || mine.User != user || !mine.Until.Equal(now.Add(365*24*time.Hour)) || len(mine.Goods) != 2 {
		t.Fatalf("my claim: %+v", mine)
	}

	if claims[0].Brigade.String() > claims[1].Brigade.String() {
		t.Fatal("claims must be sorted by brigade")
	}

	if n := len(Collect(nil, cfg, now)); n != 0 {
		t.Fatalf("empty feed: %d", n)
	}
}
