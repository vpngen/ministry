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
	"net/url"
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

	// The partner dispatches partner_api calls by the token's sub claim, not by
	// the path: a revoke POST with sub list_keys answered the whole paid-users
	// feed (2026-12-18). The subjects below are our guesses until Oleg K
	// confirms them; PRO_REVOKE_SUBJECT / PRO_ISSUE_SUBJECT override.
	defaultRevokeSubject = "revoke"
	defaultIssueSubject  = "issue"

	// The billing admin API (the panel's own calls, 2026-12-18): a static
	// password as Bearer, goods created by Telegram id or e-mail.
	defaultAdminPath = "/api"
	adminCreateGood  = "create_new_good"
)

var (
	ErrNoIssueEndpoint     = errors.New("the partner has no issue endpoint yet (PRO_ISSUE_URL and PRO_ADMIN_TOKEN unset): add the good by hand in the billing admin")
	ErrNoRevokeEndpoint    = errors.New("PRO_REVOKE_URL unset")
	ErrNoAdminAPI          = errors.New("billing admin API not configured (PRO_ADMIN_TOKEN unset)")
	ErrNoBillingUser       = errors.New("no billing user for this Telegram id: reserve the brigade first")
	ErrBillingUserMismatch = errors.New("the Telegram id belongs to another billing user than the brigade")
	ErrNoTelegramID        = errors.New("the billing user has no Telegram id: the admin API creates goods by Telegram id or e-mail only")
	ErrBadAnswer           = errors.New("partner answer has the wrong shape")
	ErrPartner             = errors.New("partner error")
	ErrBadConfig           = errors.New("bad partner config")
)

// Config comes from the environment (ckpro.env; OBFS_UUID and VIP_ENDPOINT as
// in ckvip.env).
type Config struct {
	Endpoint      string // VIP_ENDPOINT host, the goods list is POST https://<Endpoint>
	KeyListURL    string // PRO_KEYLIST_URL, default https://<Endpoint>
	RevokeURL     string // PRO_REVOKE_URL, e.g. https://<admin host>/partner_api/revoke
	RevokeSubject string // PRO_REVOKE_SUBJECT: sub claim of the revoke token (the partner dispatches by it), default revoke
	IssueURL      string // PRO_ISSUE_URL, a partner_api issue keyed by user_id; empty until the partner has one
	IssueSubject  string // PRO_ISSUE_SUBJECT: sub claim of that token, default issue
	Issuer        string // PRO_PARTNER_ISSUER: iss claim of the goods-list token, default keydesk

	// The billing admin API: goods are created there by Telegram id with a
	// static password as Bearer (PRO_ADMIN_TOKEN); the users lookup checks that
	// the Telegram id's billing user is the brigade's one before anything is
	// created. AdminURL defaults to https://<host of PRO_REVOKE_URL>/api.
	AdminURL   string // PRO_ADMIN_URL
	AdminToken string // PRO_ADMIN_TOKEN, never logged

	ObfsUUID uuid.UUID // OBFS_UUID with bytes 6 and 8 masked, as in ckvip
	KeyFile  string    // keydesk-jwt.key, the ministry's partner-facing signing key

	ProductBasic []string // PRO_PRODUCT_BASIC: product ids that are a Basic key (first = the one we issue)
	ProductUnlim []string // PRO_PRODUCT_UNLIM: product ids that are an Unlim key
	ProductSub   []string // PRO_PRODUCT_SUB: the PRO subscription products (a paid good of one = PRO paid until its expiry); default the four of 2026-12-08

	MaxActiveKeys int // PRO_MAX_ACTIVE_KEYS: active partner keys a brigade may hold (default 200)
}

// DefaultMaxActiveKeys is the per-brigade cap when PRO_MAX_ACTIVE_KEYS is unset (Yusup, 2026-12-15).
const DefaultMaxActiveKeys = 200

// DefaultProductSub - the partner's PRO subscription products (Oleg K.,
// 2026-12-08): PRO month / year for the first payment after a trial, Upgrade
// month / year for VIP -> PRO. A paid good of one of them in the feed means
// "PRO paid until the good's expiry" (PRO_STATE_TRIAL.md 8.2 item 3).
var DefaultProductSub = []string{
	"c510ec38-ac7e-4557-86d7-616fc2630327", // PRO-бригада на месяц
	"f7d125ac-2d89-4af8-b094-11d819cfecf4", // PRO-бригада на год
	"8b1482a7-2999-4617-b293-02f73a7d9913", // PRO Upgrade на месяц
	"07210931-0ec4-4efd-a238-d4f5ab9b5761", // PRO Upgrade на год
}

// ConfigFromEnv reads the knobs; Enabled is false when no PRO product id is
// configured, callers then skip the partner entirely.
func ConfigFromEnv() (Config, error) {
	cfg := Config{
		Endpoint:      strings.TrimSpace(os.Getenv("VIP_ENDPOINT")),
		KeyListURL:    strings.TrimSpace(os.Getenv("PRO_KEYLIST_URL")),
		RevokeURL:     strings.TrimSpace(os.Getenv("PRO_REVOKE_URL")),
		RevokeSubject: strings.TrimSpace(os.Getenv("PRO_REVOKE_SUBJECT")),
		IssueURL:      strings.TrimSpace(os.Getenv("PRO_ISSUE_URL")),
		IssueSubject:  strings.TrimSpace(os.Getenv("PRO_ISSUE_SUBJECT")),
		Issuer:        strings.TrimSpace(os.Getenv("PRO_PARTNER_ISSUER")),
		AdminURL:      strings.TrimRight(strings.TrimSpace(os.Getenv("PRO_ADMIN_URL")), "/"),
		AdminToken:    strings.TrimSpace(os.Getenv("PRO_ADMIN_TOKEN")),
		ProductBasic:  splitList(os.Getenv("PRO_PRODUCT_BASIC")),
		ProductUnlim:  splitList(os.Getenv("PRO_PRODUCT_UNLIM")),
		ProductSub:    splitList(os.Getenv("PRO_PRODUCT_SUB")),

		MaxActiveKeys: DefaultMaxActiveKeys,
	}

	if len(cfg.ProductSub) == 0 {
		cfg.ProductSub = append([]string(nil), DefaultProductSub...)
	}

	if cfg.RevokeSubject == "" {
		cfg.RevokeSubject = defaultRevokeSubject
	}

	if cfg.IssueSubject == "" {
		cfg.IssueSubject = defaultIssueSubject
	}

	if cfg.AdminURL == "" && cfg.RevokeURL != "" {
		if u, err := url.Parse(cfg.RevokeURL); err == nil && u.Host != "" {
			cfg.AdminURL = u.Scheme + "://" + u.Host + defaultAdminPath
		}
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

// Issue styles: how a key is created at the partner.
const (
	IssueStyleNone  = ""      // nothing configured: by hand in the billing admin
	IssueStyleAdmin = "admin" // the billing admin API, by Telegram id, static password
	IssueStyleAPI   = "api"   // a partner_api endpoint keyed by user_id (not provided yet)
)

// IssueStyle picks the way keys are created: the admin API when its token is
// set, else the partner_api endpoint when its URL is set, else none.
func (c Config) IssueStyle() string {
	switch {
	case c.AdminToken != "" && c.AdminURL != "":
		return IssueStyleAdmin
	case c.IssueURL != "":
		return IssueStyleAPI
	default:
		return IssueStyleNone
	}
}

// Enabled: at least one PRO product id is known.
func (c Config) Enabled() bool {
	return len(c.ProductBasic)+len(c.ProductUnlim) > 0
}

// IsSubscription: the product is one of the PRO subscription products.
func (c Config) IsSubscription(productID string) bool {
	productID = strings.ToLower(strings.TrimSpace(productID))

	for _, p := range c.ProductSub {
		if p == productID {
			return true
		}
	}

	return false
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
// feed token (iss ministry, aud ministry+socket) with the given subject, which
// is what the partner dispatches on: sub list_keys is the feed, so revoke and
// issue must carry their own subjects (Config.RevokeSubject / IssueSubject).
func (c *Client) token(forBrigade *uuid.UUID, subject string) (string, error) {
	if subject == "" {
		subject = ministrySubject
	}

	opts := jwtsvc.KeydeskTokenOptions{
		Issuer:        "ministry",
		Subject:       subject,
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

// do POSTs a JSON body (or nothing) with a bearer.
func (c *Client) do(ctx context.Context, url, token string, body any) (int, []byte, error) {
	return c.doMethod(ctx, http.MethodPost, url, token, body)
}

// doMethod is the one HTTP call of the client. The bearer never reaches an
// error message or a log line: errors quote the answer, never the request.
func (c *Client) doMethod(ctx context.Context, method, url, token string, body any) (int, []byte, error) {
	var rd io.Reader

	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, fmt.Errorf("marshal: %w", err)
		}

		rd = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, url, rd)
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

// Feed is the partner's whole paid-users feed, the list ckvip polls every
// minute: every active good of every user with its product and expiry. Same
// URL as a user's goods list; the ministry token (sub list_keys) selects it.
func (c *Client) Feed(ctx context.Context) ([]Good, []byte, error) {
	tok, err := c.token(nil, "")
	if err != nil {
		return nil, nil, fmt.Errorf("token: %w", err)
	}

	status, payload, err := c.do(ctx, c.cfg.KeyListURL, tok, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("feed: %w", err)
	}

	if status != http.StatusOK {
		return nil, payload, fmt.Errorf("%w: feed: HTTP %d: %.200s", ErrPartner, status, payload)
	}

	var list listResponse
	if err := json.Unmarshal(payload, &list); err != nil {
		return nil, payload, fmt.Errorf("%w: feed: %w: %.200s", ErrBadAnswer, err, payload)
	}

	if list.Result != "success" {
		return nil, payload, fmt.Errorf("%w: feed: result %q", ErrPartner, list.Result)
	}

	return list.Data, payload, nil
}

// Goods lists the goods of one partner user (brigade) with their content.
func (c *Client) Goods(ctx context.Context, userID uuid.UUID) ([]Good, []byte, error) {
	tok, err := c.token(&userID, "")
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
// An answer shaped like the goods feed means the token subject was taken for
// list_keys and nothing was revoked: that is an error, never a success.
func (c *Client) Revoke(ctx context.Context, goodID string) ([]byte, error) {
	if c.cfg.RevokeURL == "" {
		return nil, ErrNoRevokeEndpoint
	}

	tok, err := c.token(nil, c.cfg.RevokeSubject)
	if err != nil {
		return nil, fmt.Errorf("token: %w", err)
	}

	status, payload, err := c.do(ctx, c.cfg.RevokeURL, tok, map[string]string{"good_id": goodID})
	if err != nil {
		return nil, fmt.Errorf("revoke: %w", err)
	}

	if err := checkNotFeed("revoke", goodID, payload); err != nil {
		return payload, err
	}

	return payload, checkStatus("revoke", status, payload)
}

// checkNotFeed rejects a 200 whose data is a goods list of other goods: the
// partner answered the list_keys action instead of ours.
func checkNotFeed(what, goodID string, payload []byte) error {
	var r struct {
		Data []struct {
			GoodID string `json:"good_id"`
		} `json:"data"`
	}

	if json.Unmarshal(payload, &r) != nil || len(r.Data) == 0 {
		return nil
	}

	for _, g := range r.Data {
		if g.GoodID != goodID {
			return fmt.Errorf("%w: %s answered a goods list of %d rows (the token subject was taken for list_keys; check PRO_%s_SUBJECT)",
				ErrBadAnswer, what, len(r.Data), strings.ToUpper(what))
		}
	}

	return nil
}

// Issue asks the partner for a new good of a product for the user through a
// partner_api endpoint keyed by user_id (PRO_ISSUE_URL; the shape we asked
// Oleg K. for, PRO_STATE_TRIAL.md 7, call block 1). The callers pick the new
// good up with Goods, so only the result flag of the answer is read here. For
// the billing admin API see IssueFor.
func (c *Client) Issue(ctx context.Context, userID uuid.UUID, productID, requestID string) ([]byte, error) {
	if c.cfg.IssueURL == "" {
		return nil, ErrNoIssueEndpoint
	}

	tok, err := c.token(nil, c.cfg.IssueSubject)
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

	if err := checkNotFeed("issue", "", payload); err != nil {
		return payload, err
	}

	return payload, checkStatus("issue", status, payload)
}

// AdminUser is one row of the billing admin's users lookup.
type AdminUser struct {
	DBID       int64     // user_db_id
	UserID     uuid.UUID // user_id: for a reserved brigade this is the obfuscated brigade id
	TelegramID string    // user_telegram_id
	Email      string    // user_email
	Created    string    // user_creation_datetime
}

// IssuedGood is what the billing admin answers to a created good.
type IssuedGood struct {
	UserIdentity string // the Telegram id or e-mail the good was attached to
	Content      string // good_content: the key document (JSON in clear, see socketkey.DecodeJSON)
}

// adminUserRow is one row of the billing admin's users lookup, as the API
// prints it; see adminUsers.
type adminUserRow struct {
	DBID       int64  `json:"user_db_id"`
	UserID     string `json:"user_id"`
	TelegramID string `json:"user_telegram_id"`
	Email      string `json:"user_email"`
	Created    string `json:"user_creation_datetime"`
}

// adminUsers runs one users lookup of the billing admin API (GET /users?<query>).
func (c *Client) adminUsers(ctx context.Context, query string) ([]adminUserRow, error) {
	if c.cfg.IssueStyle() != IssueStyleAdmin {
		return nil, ErrNoAdminAPI
	}

	status, payload, err := c.doMethod(ctx, http.MethodGet, c.cfg.AdminURL+"/users?"+query, c.cfg.AdminToken, nil)
	if err != nil {
		return nil, fmt.Errorf("users lookup: %w", err)
	}

	if status != http.StatusOK {
		return nil, fmt.Errorf("%w: users lookup: HTTP %d: %.200s", ErrPartner, status, payload)
	}

	var r struct {
		Total int            `json:"total"`
		Data  []adminUserRow `json:"data"`
	}

	if err := json.Unmarshal(payload, &r); err != nil {
		return nil, fmt.Errorf("%w: users lookup: %w: %.200s", ErrBadAnswer, err, payload)
	}

	return r.Data, nil
}

func (r adminUserRow) user() (*AdminUser, error) {
	id, err := uuid.Parse(r.UserID)
	if err != nil {
		return nil, fmt.Errorf("%w: users lookup: user_id %q: %w", ErrBadAnswer, r.UserID, err)
	}

	return &AdminUser{DBID: r.DBID, UserID: id, TelegramID: r.TelegramID, Email: r.Email, Created: r.Created}, nil
}

// LookupUser finds the billing user of a Telegram id through the admin API.
// ErrNoBillingUser when there is none. The Telegram id is used for the call
// only and does not end up anywhere else.
func (c *Client) LookupUser(ctx context.Context, telegramID string) (*AdminUser, error) {
	telegramID = strings.TrimSpace(telegramID)
	if telegramID == "" {
		return nil, fmt.Errorf("%w: empty Telegram id", ErrBadConfig)
	}

	rows, err := c.adminUsers(ctx, "user_telegram_id="+url.QueryEscape(telegramID))
	if err != nil {
		return nil, err
	}

	for _, d := range rows {
		if d.TelegramID == telegramID {
			return d.user()
		}
	}

	return nil, ErrNoBillingUser
}

// LookupUserByID finds the billing user by our user id (for a reserved brigade
// the obfuscated brigade id): GET /users?user_id=<uuid>, confirmed to filter on
// 2026-12-21. The answer carries the user's Telegram id, which IssueFor needs;
// so a key can be created for a brigade by anyone who knows the brigade, not
// only by the bot that knows the chat. ErrNoBillingUser when the partner lists
// no such user (the brigade was never reserved).
func (c *Client) LookupUserByID(ctx context.Context, userID uuid.UUID) (*AdminUser, error) {
	if userID == uuid.Nil {
		return nil, fmt.Errorf("%w: empty user id", ErrBadConfig)
	}

	rows, err := c.adminUsers(ctx, "user_id="+url.QueryEscape(userID.String()))
	if err != nil {
		return nil, err
	}

	for _, d := range rows {
		id, err := uuid.Parse(d.UserID)
		if err != nil || id != userID {
			continue
		}

		return d.user()
	}

	return nil, ErrNoBillingUser
}

// IssueFor creates one good of a product for a Telegram id through the billing
// admin API (the panel's "Add goods"). The answer carries the key document at
// once but no good_id; the callers store the decoded key and let the next
// goods sync attach the good_id. No idempotency on the partner side: the
// callers must guard with their own request journal before calling.
func (c *Client) IssueFor(ctx context.Context, telegramID, productID string) (*IssuedGood, []byte, error) {
	if c.cfg.IssueStyle() != IssueStyleAdmin {
		return nil, nil, ErrNoAdminAPI
	}

	telegramID = strings.TrimSpace(telegramID)
	if telegramID == "" || productID == "" {
		return nil, nil, fmt.Errorf("%w: empty Telegram id or product", ErrBadConfig)
	}

	body := map[string]string{"action": adminCreateGood, "product_id": productID, "user_idenity": telegramID}

	status, payload, err := c.doMethod(ctx, http.MethodPost, c.cfg.AdminURL+"/goods", c.cfg.AdminToken, body)
	if err != nil {
		return nil, nil, fmt.Errorf("create good: %w", err)
	}

	if status < 200 || status >= 300 {
		return nil, payload, fmt.Errorf("%w: create good: HTTP %d: %.200s", ErrPartner, status, payload)
	}

	var r struct {
		Data struct {
			UserIdentity string `json:"user_identity"`
			Content      string `json:"good_content"`
		} `json:"data"`
		Error json.RawMessage `json:"error"`
	}

	if err := json.Unmarshal(payload, &r); err != nil {
		return nil, payload, fmt.Errorf("%w: create good: %w: %.200s", ErrBadAnswer, err, payload)
	}

	if r.Data.Content == "" {
		return nil, payload, fmt.Errorf("%w: create good: no good_content in the answer: %.200s", ErrBadAnswer, payload)
	}

	return &IssuedGood{UserIdentity: r.Data.UserIdentity, Content: r.Data.Content}, payload, nil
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
