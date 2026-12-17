// Package partner talks to the VIP/PRO key partner (vip.vpn.works and its
// billing admin) for PRO socket keys: the goods list of one brigade (the same
// POST the keydesk makes in the browser, with good_content), revoke by good_id
// and, once the partner exposes it, issue by product. Shared by proctl and
// ckpro. Every call goes to the partner hosts ckvip already polls every
// minute; the callers cap how many brigades they touch per run.
package partner

import (
	"bytes"
	"context"
	"crypto"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	jwtsvc "github.com/vpngen/keydesk/pkg/jwt"
)

const (
	KindBasic = "basic"
	KindUnlim = "unlim"

	keydeskJwtDefaultDir      = "/etc/vgdept"
	keydeskJwtPrivkeyFileName = "keydesk-jwt.key"
	etcSubdir                 = "vg-keydesk"
	defaultEndpoint           = "vip.vpn.works"
	defaultIssuer             = "keydesk"   // the goods list is answered for the token subject, like a keydesk token
	ministrySubject           = "list_keys" // the subject ckvip uses on the partner feed
	tokenTTL                  = 10 * time.Minute
	requestTimeout            = 30 * time.Second
	maxBody                   = 4 << 20
)

var (
	ErrNoIssueEndpoint  = errors.New("the partner has no issue endpoint yet (PRO_ISSUE_URL unset): add the good by hand in the billing admin")
	ErrNoRevokeEndpoint = errors.New("PRO_REVOKE_URL unset")
	ErrPartner          = errors.New("partner error")
	ErrBadConfig        = errors.New("bad partner config")
)

// Config comes from the environment (ckpro.env; OBFS_UUID and VIP_ENDPOINT as
// in ckvip.env).
type Config struct {
	Endpoint   string // VIP_ENDPOINT host, the goods list is POST https://<Endpoint>
	KeyListURL string // PRO_KEYLIST_URL, default https://<Endpoint>
	RevokeURL  string // PRO_REVOKE_URL, e.g. https://<admin host>/partner_api/revoke
	IssueURL   string // PRO_ISSUE_URL, empty until the partner has one
	Issuer     string // PRO_PARTNER_ISSUER: iss claim of the goods-list token, default keydesk

	ObfsUUID uuid.UUID // OBFS_UUID with bytes 6 and 8 masked, as in ckvip
	KeyFile  string    // keydesk-jwt.key, the ministry's partner-facing signing key

	ProductBasic []string // PRO_PRODUCT_BASIC: product ids that are a Basic key (first = the one we issue)
	ProductUnlim []string // PRO_PRODUCT_UNLIM: product ids that are an Unlim key

	MaxActiveKeys int // PRO_MAX_ACTIVE_KEYS: active partner keys a brigade may hold (default 200)
}

// DefaultMaxActiveKeys is the per-brigade cap when PRO_MAX_ACTIVE_KEYS is unset (Yusup, 2026-12-15).
const DefaultMaxActiveKeys = 200

// ConfigFromEnv reads the knobs; Enabled is false when no PRO product id is
// configured, callers then skip the partner entirely.
func ConfigFromEnv() (Config, error) {
	cfg := Config{
		Endpoint:     strings.TrimSpace(os.Getenv("VIP_ENDPOINT")),
		KeyListURL:   strings.TrimSpace(os.Getenv("PRO_KEYLIST_URL")),
		RevokeURL:    strings.TrimSpace(os.Getenv("PRO_REVOKE_URL")),
		IssueURL:     strings.TrimSpace(os.Getenv("PRO_ISSUE_URL")),
		Issuer:       strings.TrimSpace(os.Getenv("PRO_PARTNER_ISSUER")),
		ProductBasic: splitList(os.Getenv("PRO_PRODUCT_BASIC")),
		ProductUnlim: splitList(os.Getenv("PRO_PRODUCT_UNLIM")),

		MaxActiveKeys: DefaultMaxActiveKeys,
	}

	if v := strings.TrimSpace(os.Getenv("PRO_MAX_ACTIVE_KEYS")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return cfg, fmt.Errorf("%w: PRO_MAX_ACTIVE_KEYS %q", ErrBadConfig, v)
		}

		cfg.MaxActiveKeys = n
	}

	if cfg.Endpoint == "" {
		cfg.Endpoint = defaultEndpoint
	}

	if cfg.KeyListURL == "" {
		cfg.KeyListURL = "https://" + cfg.Endpoint
	}

	if cfg.Issuer == "" {
		cfg.Issuer = defaultIssuer
	}

	if !cfg.Enabled() {
		return cfg, nil
	}

	obfs, err := uuid.Parse(strings.TrimSpace(os.Getenv("OBFS_UUID")))
	if err != nil {
		return cfg, fmt.Errorf("%w: OBFS_UUID: %w", ErrBadConfig, err)
	}

	cfg.ObfsUUID = MaskObfs(obfs)

	fn, err := lookupKeyFile(strings.TrimSpace(os.Getenv("PRO_JWT_KEY")))
	if err != nil {
		return cfg, err
	}

	cfg.KeyFile = fn

	return cfg, nil
}

// MaskObfs applies the ckvip/keydesk mask to the obfuscation uuid.
func MaskObfs(obfs uuid.UUID) uuid.UUID {
	obfs[6] &= 0x0F
	obfs[8] &= 0x3F

	return obfs
}

func splitList(s string) []string {
	var out []string

	for _, p := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '\t' }) {
		if p = strings.ToLower(strings.TrimSpace(p)); p != "" {
			out = append(out, p)
		}
	}

	return out
}

func lookupKeyFile(explicit string) (string, error) {
	if explicit != "" {
		if _, err := os.Stat(explicit); err != nil {
			return "", fmt.Errorf("%w: PRO_JWT_KEY %s: %w", ErrBadConfig, explicit, err)
		}

		return explicit, nil
	}

	candidates := []string{filepath.Join(keydeskJwtDefaultDir, keydeskJwtPrivkeyFileName)}

	if u, err := user.Current(); err == nil {
		candidates = append(candidates, filepath.Join(u.HomeDir, keydeskJwtPrivkeyFileName))
	}

	if p, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(p), etcSubdir, keydeskJwtPrivkeyFileName))
	}

	for _, fn := range candidates {
		if _, err := os.Stat(fn); err == nil {
			return fn, nil
		}
	}

	return "", fmt.Errorf("%w: %s not found in %s", ErrBadConfig, keydeskJwtPrivkeyFileName, strings.Join(candidates, ", "))
}

// Enabled: at least one PRO product id is known.
func (c Config) Enabled() bool {
	return len(c.ProductBasic)+len(c.ProductUnlim) > 0
}

// KindOf maps a product id to basic | unlim; ok is false for any other product
// (VIP goods and whatever else the partner lists).
func (c Config) KindOf(productID string) (string, bool) {
	productID = strings.ToLower(strings.TrimSpace(productID))

	for _, id := range c.ProductBasic {
		if id == productID {
			return KindBasic, true
		}
	}

	for _, id := range c.ProductUnlim {
		if id == productID {
			return KindUnlim, true
		}
	}

	return "", false
}

// ProductFor is the product id we issue for a kind.
func (c Config) ProductFor(kind string) (string, error) {
	switch kind {
	case KindBasic:
		if len(c.ProductBasic) > 0 {
			return c.ProductBasic[0], nil
		}
	case KindUnlim:
		if len(c.ProductUnlim) > 0 {
			return c.ProductUnlim[0], nil
		}
	default:
		return "", fmt.Errorf("%w: kind %q", ErrBadConfig, kind)
	}

	return "", fmt.Errorf("%w: no product id for kind %s", ErrBadConfig, kind)
}

// UserID is the partner's id of a brigade (obfuscated uuid); the same XOR
// maps it back.
func (c Config) UserID(brigadeID uuid.UUID) uuid.UUID {
	var out uuid.UUID

	for i := range out {
		out[i] = brigadeID[i] ^ c.ObfsUUID[i]
	}

	return out
}

// Good is one row of the partner's goods list.
type Good struct {
	UserID    uuid.UUID `json:"user_id"`
	GoodID    string    `json:"good_id"`
	Content   string    `json:"good_content"`
	Expiry    time.Time `json:"good_expiry_datetime"`
	ProductID string    `json:"product_id"`
	Price     string    `json:"product_price"`
	Currency  string    `json:"product_currency"`
	Provider  string    `json:"product_provider"`
}

type listResponse struct {
	Result string `json:"result"`
	Data   []Good `json:"data"`
}

type statusResponse struct {
	Result  string          `json:"result"`
	Message string          `json:"message"`
	Error   json.RawMessage `json:"error"`
	Data    json.RawMessage `json:"data"`
}

// Client signs its own tokens with the ministry key.
type Client struct {
	cfg    Config
	http   *http.Client
	sign   crypto.PrivateKey
	keyID  string
	method gojwt.SigningMethod
}

// New reads the signing key. An http.Client may be injected (tests).
func New(cfg Config, hc *http.Client) (*Client, error) {
	if hc == nil {
		hc = &http.Client{Timeout: requestTimeout}
	}

	method, priv, _, keyID, err := jwtsvc.ReadPrivateSSHKey(cfg.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", cfg.KeyFile, err)
	}

	return &Client{cfg: cfg, http: hc, sign: priv, keyID: keyID, method: method}, nil
}

// Config returns the client's configuration.
func (c *Client) Config() Config {
	return c.cfg
}

// token mints a short-lived token. For the goods list the token looks like a
// keydesk token of the brigade (iss keydesk, sub = partner user id, aud
// keydesk+socket, vip true); for the partner_api calls it looks like the ckvip
// feed token (iss ministry, sub list_keys, aud ministry+socket).
func (c *Client) token(forBrigade *uuid.UUID) (string, error) {
	opts := jwtsvc.KeydeskTokenOptions{
		Issuer:        "ministry",
		Subject:       ministrySubject,
		Audience:      []string{"ministry", "socket"},
		SigningMethod: c.method,
		VipURL:        c.cfg.Endpoint,
	}

	vip := false

	if forBrigade != nil {
		opts.Issuer = c.cfg.Issuer
		opts.Subject = forBrigade.String()
		opts.Audience = []string{"keydesk", "socket"}
		vip = true
	}

	issuer := jwtsvc.NewKeydeskTokenIssuer(c.sign, c.keyID, opts)

	return issuer.Sign(issuer.CreateToken(tokenTTL, vip))
}

func (c *Client) do(ctx context.Context, url, token string, body any) (int, []byte, error) {
	var rd io.Reader

	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, fmt.Errorf("marshal: %w", err)
		}

		rd = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, rd)
	if err != nil {
		return 0, nil, fmt.Errorf("request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")

	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("do: %w", err)
	}
	defer resp.Body.Close()

	payload, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("read: %w", err)
	}

	return resp.StatusCode, payload, nil
}

// Goods lists the goods of one partner user (brigade) with their content.
func (c *Client) Goods(ctx context.Context, userID uuid.UUID) ([]Good, []byte, error) {
	tok, err := c.token(&userID)
	if err != nil {
		return nil, nil, fmt.Errorf("token: %w", err)
	}

	status, payload, err := c.do(ctx, c.cfg.KeyListURL, tok, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("goods: %w", err)
	}

	if status != http.StatusOK {
		return nil, payload, fmt.Errorf("%w: goods: HTTP %d: %.200s", ErrPartner, status, payload)
	}

	var r listResponse
	if err := json.Unmarshal(payload, &r); err != nil {
		return nil, payload, fmt.Errorf("%w: goods: %w: %.200s", ErrPartner, err, payload)
	}

	if r.Result != "success" {
		return nil, payload, fmt.Errorf("%w: goods: result %q", ErrPartner, r.Result)
	}

	// the partner answers for the token subject; keep only that user's rows anyway
	out := r.Data[:0]

	for _, g := range r.Data {
		if g.UserID == userID {
			out = append(out, g)
		}
	}

	return out, payload, nil
}

// Revoke deactivates one good. A partner answer that the good is already
// revoked counts as success (the callers reconcile with Goods afterwards).
func (c *Client) Revoke(ctx context.Context, goodID string) ([]byte, error) {
	if c.cfg.RevokeURL == "" {
		return nil, ErrNoRevokeEndpoint
	}

	tok, err := c.token(nil)
	if err != nil {
		return nil, fmt.Errorf("token: %w", err)
	}

	status, payload, err := c.do(ctx, c.cfg.RevokeURL, tok, map[string]string{"good_id": goodID})
	if err != nil {
		return nil, fmt.Errorf("revoke: %w", err)
	}

	return payload, checkStatus("revoke", status, payload)
}

// Issue asks the partner for a new good of a product for the user. The
// request and answer shapes are the ones we asked Oleg K. for
// (PRO_STATE_TRIAL.md 7, call block 1); the callers pick the new good up with
// Goods, so only the result flag of the answer is read here.
func (c *Client) Issue(ctx context.Context, userID uuid.UUID, productID, requestID string) ([]byte, error) {
	if c.cfg.IssueURL == "" {
		return nil, ErrNoIssueEndpoint
	}

	tok, err := c.token(nil)
	if err != nil {
		return nil, fmt.Errorf("token: %w", err)
	}

	body := map[string]string{"user_id": userID.String(), "product_id": productID}
	if requestID != "" {
		body["request_id"] = requestID
	}

	status, payload, err := c.do(ctx, c.cfg.IssueURL, tok, body)
	if err != nil {
		return nil, fmt.Errorf("issue: %w", err)
	}

	return payload, checkStatus("issue", status, payload)
}

func checkStatus(what string, status int, payload []byte) error {
	var r statusResponse

	_ = json.Unmarshal(payload, &r)

	switch {
	case status >= 200 && status < 300 && (r.Result == "" || r.Result == "success"):
		return nil
	case status >= 200 && status < 300 && strings.Contains(strings.ToLower(string(payload)), "already"):
		return nil
	default:
		return fmt.Errorf("%w: %s: HTTP %d result %q: %.200s", ErrPartner, what, status, r.Result, payload)
	}
}
