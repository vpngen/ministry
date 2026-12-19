package main

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

// collectPaidUsers: PRO goods leave the VIP fold, VIP goods of one user are
// counted with the latest expiry, an empty skip set changes nothing.
func TestCollectPaidUsersSkipsPRO(t *testing.T) {
	obfs := uuid.MustParse("d8fc0859-c1a4-4d29-94e1-4fdea70ff8b8")
	obfs[6] &= 0x0F
	obfs[8] &= 0x3F

	vipUser := uuid.New()
	proUser := uuid.New()
	mixed := uuid.New()

	t1 := time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC)
	t2 := time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC)

	data := []PaidUser{
		{UserID: vipUser, GoodID: "v1", ProductID: "fafe1be0-79c8-4c1c-8351-a4c3947e5e50", ProductProvider: "Tribute", GoodExpiryDateTime: t1},
		{UserID: vipUser, GoodID: "v2", ProductID: "5a8b8a92-88d9-4dab-b8bd-13c4c718d289", ProductProvider: "Tribute", GoodExpiryDateTime: t2}, // a Tribute VIP key, its own product id
		{UserID: proUser, GoodID: "p1", ProductID: "6483DAC0-72A3-43B5-9E9B-85E55ED19BDB", ProductProvider: "Debit", GoodExpiryDateTime: t2},   // a Debit PRO key, upper-cased
		{UserID: proUser, GoodID: "p2", ProductID: "c510ec38-ac7e-4557-86d7-616fc2630327", ProductProvider: "Gatepay", GoodExpiryDateTime: t2},
		{UserID: mixed, GoodID: "m1", ProductID: "fafe1be0-79c8-4c1c-8351-a4c3947e5e50", ProductProvider: "Tribute", GoodExpiryDateTime: t1},
		{UserID: mixed, GoodID: "m2", ProductID: "ad5de1de-b48f-474a-9987-7bb567f38418", ProductProvider: "Gatepay", GoodExpiryDateTime: t2},
	}

	skip := parseProductIDs(" c510ec38-ac7e-4557-86d7-616fc2630327, 6483dac0-72a3-43b5-9e9b-85e55ed19bdb ,ad5de1de-b48f-474a-9987-7bb567f38418,")

	brigades, skipped := collectPaidUsers(data, obfs, skip)

	if len(skipped) != 3 {
		t.Fatalf("skipped %d, want 3: %+v", len(skipped), skipped)
	}

	if len(brigades) != 2 {
		t.Fatalf("brigades %d, want 2 (the PRO-only user must not be VIP): %+v", len(brigades), brigades)
	}

	if b := brigades[obfs2uuid(vipUser, obfs)]; b.UsersCount != 2 || !b.ExpiredAt.Equal(t2) || b.RawBrigadeID != vipUser {
		t.Fatalf("vip user: %+v", b)
	}

	// the mixed user keeps only its VIP good: one good, the VIP expiry, not the PRO key's
	if b := brigades[obfs2uuid(mixed, obfs)]; b.UsersCount != 1 || !b.ExpiredAt.Equal(t1) {
		t.Fatalf("mixed user: %+v", b)
	}

	if _, ok := brigades[obfs2uuid(proUser, obfs)]; ok {
		t.Fatal("a user with PRO goods only must not become VIP")
	}

	// no skip set: the old behaviour, every good is VIP
	all, none := collectPaidUsers(data, obfs, parseProductIDs(""))
	if len(none) != 0 || len(all) != 3 || all[obfs2uuid(proUser, obfs)].UsersCount != 2 {
		t.Fatalf("empty skip set: %d skipped, %d brigades", len(none), len(all))
	}
}
