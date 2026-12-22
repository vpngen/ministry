package partner

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func writeTestKey(t *testing.T) string {
	t.Helper()

	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	der, err := x509.MarshalECPrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}

	fn := filepath.Join(t.TempDir(), "keydesk-jwt.key")
	if err := os.WriteFile(fn, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}

	return fn
}

// claims of the bearer, unverified: the test checks what we send, not the signature.
func bearerClaims(t *testing.T, r *http.Request) map[string]any {
	t.Helper()

	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	parts := strings.Split(tok, ".")

	if len(parts) != 3 {
		t.Fatalf("no bearer token: %q", r.Header.Get("Authorization"))
	}

	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}

	var m map[string]any
	if err := json.Unmarshal(payload, &m); err != nil {
		t.Fatal(err)
	}

	return m
}

func TestClient(t *testing.T) {
	obfs := uuid.MustParse("d8fc0859-c1a4-4d29-94e1-4fdea70ff8b8")
	brigade := uuid.MustParse("4b4e21c4-1111-4222-8333-444455556666")

	cfg := Config{ProductBasic: []string{"6483dac0-72a3-43b5-9e9b-85e55ed19bdb"}, ProductUnlim: []string{"fb920f9a-c967-42dd-a452-7d7f568b4eea"}}
	cfg.ProductSub = DefaultProductSub // ConfigFromEnv fills this default; a literal config must set it
	cfg.ObfsUUID = MaskObfs(obfs)
	cfg.KeyFile = writeTestKey(t)
	cfg.Issuer = defaultIssuer
	cfg.Endpoint = "vip.example"

	user := cfg.UserID(brigade)
	if cfg.UserID(user) != brigade {
		t.Fatal("UserID must be its own inverse")
	}

	if user == brigade {
		t.Fatal("UserID must obfuscate")
	}

	var revoked []string

	const adminPassword = "admin-password-not-a-jwt"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// the billing admin API: a static password as bearer, GET for lookups
		if strings.HasPrefix(r.URL.Path, "/api/") {
			if r.Header.Get("Authorization") != "Bearer "+adminPassword {
				w.WriteHeader(http.StatusForbidden)
				w.Write([]byte(`{"error":"No valid credentials"}`))

				return
			}

			switch {
			case r.URL.Path == "/api/users" && r.Method == http.MethodGet:
				// the panel filters by Telegram id; user_id works too (probe 2026-12-21)
				if q := r.URL.Query(); q.Get("user_telegram_id") != "331826578" && q.Get("user_id") != user.String() {
					w.Write([]byte(`{"database":"vip","page":1,"limit":100,"total":0,"data":[]}`))

					return
				}

				w.Write([]byte(`{"database":"vip","page":1,"limit":100,"total":1,"data":[{"user_db_id":23450,"user_id":"` + user.String() +
					`","user_creation_datetime":"2026-04-15 04:42:48","user_email":null,"user_telegram_id":"331826578","user_telegram_nick":null}]}`))
			case r.URL.Path == "/api/goods" && r.Method == http.MethodPost:
				body, _ := io.ReadAll(r.Body)

				var m map[string]string
				json.Unmarshal(body, &m)

				if m["action"] != "create_new_good" || m["user_idenity"] != "331826578" || m["product_id"] != "6483dac0-72a3-43b5-9e9b-85e55ed19bdb" {
					t.Errorf("create good body: %s", body)
				}

				w.Write([]byte(`{"data":{"user_identity":"331826578","good_content":"{\"config\":{\"version\":1,\"name\":\"VPN_12_1\",\"domain\":\"media.example\",\"extended\":0},\"protocol0\":{\"publicKey\":\"pk\",\"id\":\"532c5a27-fda3-4346-8cfa-019dbbe6f247\",\"shortId\":\"b34c\",\"address\":\"media.example\",\"port\":443,\"serverName\":\"www.google.com\"},\"shadowsocks\":{\"host\":\"media.example\",\"port\":39149,\"cipher\":\"chacha20-ietf-poly1305\",\"password\":\"pw\"}}"}}`))
			default:
				t.Errorf("unexpected admin call %s %s", r.Method, r.URL.Path)
			}

			return
		}

		if r.Method != http.MethodPost {
			t.Errorf("method %s", r.Method)
		}

		claims := bearerClaims(t, r)

		switch r.URL.Path {
		case "/":
			// the ministry token (sub list_keys) selects the whole paid-users feed
			if claims["iss"] == "ministry" && claims["sub"] == ministrySubject {
				json.NewEncoder(w).Encode(map[string]any{"result": "success", "data": []map[string]any{
					{"user_id": user.String(), "good_id": "sub1", "good_expiry_datetime": "2027-01-21T10:00:00Z",
						"product_id": "C510EC38-AC7E-4557-86D7-616FC2630327", "product_provider": "Gatepay", "product_price": "20", "product_currency": "EUR"},
					{"user_id": user.String(), "good_id": "g1", "good_expiry_datetime": "2027-01-06T23:40:11Z", "product_id": "6483dac0-72a3-43b5-9e9b-85e55ed19bdb", "product_provider": "Debit"},
					{"user_id": uuid.New().String(), "good_id": "vip1", "good_expiry_datetime": "2027-02-01T00:00:00Z", "product_id": "fafe1be0-79c8-4c1c-8351-a4c3947e5e50", "product_provider": "Tribute"},
				}})

				return
			}

			if claims["iss"] != "keydesk" || claims["sub"] != user.String() || claims["vip"] != true {
				t.Errorf("goods token claims: %v", claims)
			}

			json.NewEncoder(w).Encode(map[string]any{"result": "success", "data": []map[string]any{
				{"user_id": user.String(), "good_id": "g1", "good_content": "https://s3/g19n.html?search=2abc",
					"good_expiry_datetime": "2027-01-06T23:40:11Z", "product_id": "6483dac0-72a3-43b5-9e9b-85e55ed19bdb", "product_provider": "Debit"},
				{"user_id": uuid.New().String(), "good_id": "other", "good_content": "x"},
			}})
		case "/partner_api/revoke":
			if claims["iss"] != "ministry" || claims["sub"] != defaultRevokeSubject {
				t.Errorf("revoke token claims: %v", claims)
			}

			body, _ := io.ReadAll(r.Body)

			var m map[string]string
			json.Unmarshal(body, &m)

			switch m["good_id"] {
			case "g1":
				revoked = append(revoked, m["good_id"])
				w.Write([]byte(`{"result":"success"}`))
			case "g1-again":
				w.Write([]byte(`{"result":"error","message":"good already revoked"}`))
			case "feed":
				// what the partner did on 2026-12-18 with a list_keys token: the whole feed, HTTP 200
				w.Write([]byte(`{"result":"success","data":[{"user_id":"` + uuid.New().String() + `","good_id":"a1","product_id":"fafe1be0-79c8-4c1c-8351-a4c3947e5e50"},{"user_id":"` + uuid.New().String() + `","good_id":"a2"}]}`))
			default:
				w.WriteHeader(http.StatusBadRequest)
				w.Write([]byte(`{"result":"error","message":"no such good"}`))
			}
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	cfg.KeyListURL = srv.URL + "/"
	cfg.RevokeURL = srv.URL + "/partner_api/revoke"
	cfg.RevokeSubject = defaultRevokeSubject

	if cfg.IssueStyle() != IssueStyleNone {
		t.Fatalf("issue style without admin token or issue url: %q", cfg.IssueStyle())
	}

	cfg.AdminURL = srv.URL + "/api"
	cfg.AdminToken = adminPassword

	if cfg.IssueStyle() != IssueStyleAdmin {
		t.Fatalf("issue style with admin token: %q", cfg.IssueStyle())
	}

	c, err := New(cfg, srv.Client())
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	if _, err := c.Revoke(ctx, "feed"); err == nil || !strings.Contains(err.Error(), "goods list") {
		t.Fatalf("a feed-shaped answer must not count as a revoke: %v", err)
	}

	u, err := c.LookupUser(ctx, "331826578")
	if err != nil || u.UserID != user || u.DBID != 23450 || u.Created != "2026-04-15 04:42:48" {
		t.Fatalf("lookup: %+v %v", u, err)
	}

	if _, err := c.LookupUser(ctx, "1"); err != ErrNoBillingUser {
		t.Fatalf("lookup of an unknown Telegram id: %v", err)
	}

	byID, err := c.LookupUserByID(ctx, user)
	if err != nil || byID.TelegramID != "331826578" || byID.DBID != 23450 || byID.UserID != user {
		t.Fatalf("lookup by user id: %+v %v", byID, err)
	}

	if _, err := c.LookupUserByID(ctx, uuid.New()); err != ErrNoBillingUser {
		t.Fatalf("lookup of an unknown user id: %v", err)
	}

	issued, _, err := c.IssueFor(ctx, "331826578", "6483dac0-72a3-43b5-9e9b-85e55ed19bdb")
	if err != nil || issued.UserIdentity != "331826578" || !strings.Contains(issued.Content, `"name":"VPN_12_1"`) {
		t.Fatalf("issue for: %+v %v", issued, err)
	}

	bad := cfg
	bad.AdminToken = "wrong"

	if c2, err := New(bad, srv.Client()); err != nil {
		t.Fatal(err)
	} else if _, err := c2.LookupUser(ctx, "331826578"); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("wrong admin password must fail with 403: %v", err)
	}

	goods, _, err := c.Goods(ctx, user)
	if err != nil {
		t.Fatalf("goods: %s", err)
	}

	if len(goods) != 1 || goods[0].GoodID != "g1" || goods[0].Expiry.Year() != 2027 || goods[0].Provider != "Debit" {
		t.Fatalf("goods: %+v", goods)
	}

	// the feed: everyone's goods, the subscription recognised whatever its case
	feed, _, err := c.Feed(ctx)
	if err != nil || len(feed) != 3 || feed[0].GoodID != "sub1" || feed[0].UserID != user || feed[0].Price != "20" {
		t.Fatalf("feed: %+v %v", feed, err)
	}

	if !cfg.IsSubscription(feed[0].ProductID) || cfg.IsSubscription(feed[1].ProductID) || cfg.IsSubscription(feed[2].ProductID) {
		t.Fatalf("subscription products: %+v", cfg.ProductSub)
	}

	if kind, ok := cfg.KindOf(goods[0].ProductID); !ok || kind != KindBasic {
		t.Fatalf("kind: %s %v", kind, ok)
	}

	if _, ok := cfg.KindOf("fafe1be0-79c8-4c1c-8351-a4c3947e5e50"); ok {
		t.Fatal("VIP product must not be a PRO kind")
	}

	if _, err := c.Revoke(ctx, "g1"); err != nil || len(revoked) != 1 {
		t.Fatalf("revoke: %v %v", err, revoked)
	}

	if _, err := c.Revoke(ctx, "g1-again"); err != nil {
		t.Fatalf("already revoked must pass: %v", err)
	}

	if _, err := c.Revoke(ctx, "nope"); err == nil {
		t.Fatal("HTTP 400 must fail")
	}

	if _, err := c.Issue(ctx, user, "p", ""); err != ErrNoIssueEndpoint {
		t.Fatalf("issue without endpoint: %v", err)
	}

	if p, err := cfg.ProductFor(KindUnlim); err != nil || p != "fb920f9a-c967-42dd-a452-7d7f568b4eea" {
		t.Fatalf("product for unlim: %s %v", p, err)
	}
}

func TestConfigFromEnvDisabled(t *testing.T) {
	t.Setenv("PRO_PRODUCT_BASIC", "")
	t.Setenv("PRO_PRODUCT_UNLIM", "")
	t.Setenv("VIP_ENDPOINT", "")

	cfg, err := ConfigFromEnv()
	if err != nil || cfg.Enabled() || cfg.KeyListURL != "https://"+defaultEndpoint {
		t.Fatalf("disabled config: %+v %v", cfg, err)
	}

	// the subscription products default to the four known ids and can be overridden
	if len(cfg.ProductSub) != 4 || !cfg.IsSubscription("F7D125AC-2D89-4AF8-B094-11D819CFECF4") {
		t.Fatalf("default subscription products: %v", cfg.ProductSub)
	}

	t.Setenv("PRO_PRODUCT_SUB", "aaaa, BBBB")

	if cfg2, err := ConfigFromEnv(); err != nil || len(cfg2.ProductSub) != 2 || !cfg2.IsSubscription("bbbb") || cfg2.IsSubscription("c510ec38-ac7e-4557-86d7-616fc2630327") {
		t.Fatalf("PRO_PRODUCT_SUB override: %v %v", cfg2.ProductSub, err)
	}

	t.Setenv("PRO_PRODUCT_SUB", "")

	t.Setenv("PRO_PRODUCT_BASIC", " A, b ")
	t.Setenv("OBFS_UUID", "not-a-uuid")

	if _, err := ConfigFromEnv(); err == nil {
		t.Fatal("bad OBFS_UUID must fail once products are set")
	}

	t.Setenv("OBFS_UUID", uuid.New().String())
	t.Setenv("PRO_JWT_KEY", writeTestKey(t))

	cfg, err = ConfigFromEnv()
	if err != nil || !cfg.Enabled() || len(cfg.ProductBasic) != 2 || cfg.ProductBasic[0] != "a" || cfg.MaxActiveKeys != DefaultMaxActiveKeys {
		t.Fatalf("enabled config: %+v %v", cfg, err)
	}

	t.Setenv("PRO_MAX_ACTIVE_KEYS", "0")

	if _, err := ConfigFromEnv(); err == nil {
		t.Fatal("PRO_MAX_ACTIVE_KEYS 0 must fail")
	}

	t.Setenv("PRO_MAX_ACTIVE_KEYS", "200")

	if cfg, err := ConfigFromEnv(); err != nil || cfg.MaxActiveKeys != 200 {
		t.Fatalf("PRO_MAX_ACTIVE_KEYS: %+v %v", cfg, err)
	}

	// subjects default, the admin URL follows the revoke host once a token is set
	cfg, err = ConfigFromEnv()
	if err != nil || cfg.RevokeSubject != defaultRevokeSubject || cfg.IssueSubject != defaultIssueSubject || cfg.IssueStyle() != IssueStyleNone {
		t.Fatalf("defaults: %+v %v", cfg, err)
	}

	t.Setenv("PRO_REVOKE_URL", "https://dbffa4ca.ffdev.cc/partner_api/revoke")
	t.Setenv("PRO_ADMIN_TOKEN", "pw")
	t.Setenv("PRO_REVOKE_SUBJECT", "revoke_good")

	cfg, err = ConfigFromEnv()
	if err != nil || cfg.AdminURL != "https://dbffa4ca.ffdev.cc/api" || cfg.IssueStyle() != IssueStyleAdmin || cfg.RevokeSubject != "revoke_good" {
		t.Fatalf("admin style: %+v %v", cfg, err)
	}

	t.Setenv("PRO_ADMIN_URL", "https://other.example/api/")

	if cfg, err := ConfigFromEnv(); err != nil || cfg.AdminURL != "https://other.example/api" {
		t.Fatalf("explicit admin url: %+v %v", cfg, err)
	}
}
