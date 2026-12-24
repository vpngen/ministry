package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"os"
	"os/user"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	jwtsvc "github.com/vpngen/keydesk/pkg/jwt"
	"github.com/vpngen/ministry/internal/billinguser"
	"github.com/vpngen/ministry/internal/partner"
	"github.com/vpngen/ministry/internal/pgsql"
)

const (
	defaultDatabaseURL        = "postgresql:///vgdept"
	defaultBrigadesSchema     = "head"
	defaultVipEndpoint        = "vip.vpn.works"
	reserveSubject            = "reserve"
	keydeskJwtDefaultDir      = "/etc/vgdept"
	keydeskJwtPrivkeyFileName = "keydesk-jwt.key"
	etcSubdir                 = "vg-keydesk"
)

type config struct {
	mock bool

	dbURL       string
	schema      string
	vipEndpoint string

	jwtIssuer jwtsvc.KeydeskTokenIssuer
}

// vipReservePayload is posted to the VIP server's partner_api/reserve endpoint.
type vipReservePayload struct {
	UserID       uuid.UUID `json:"user_id"`
	UserIdentity string    `json:"user_idenity"` // intentional typo: matches VIP server API
}

type vipReserveResponse struct {
	Result        string  `json:"result"`
	ExecutionTime float64 `json:"execution_time"`
}

type reserveResponse struct {
	OK bool `json:"ok"`
}

var errInvalidArgs = errors.New("invalid args")

func main() {
	var w io.WriteCloser

	token, brigadeID, userIdentity, chunked, jout, cfg, err := parseArgs()
	if err != nil {
		log.Fatalf("%s: Can't parse args: %s\n", LogTag, err)
	}

	switch chunked {
	case true:
		w = httputil.NewChunkedWriter(os.Stdout)
		defer w.Close()
	default:
		w = os.Stdout
	}

	db, err := pgsql.CreateDBPool(cfg.dbURL)
	if err != nil {
		fatal(w, jout, "%s: Can't create db pool: %s\n", LogTag, err)
	}

	ctx := context.Background()

	_, ok, err := checkToken(ctx, db, cfg.schema, token)
	if err != nil || !ok {
		if err != nil {
			fatal(w, jout, "%s: Can't check token: %s\n", LogTag, err)
		}

		fatal(w, jout, "%s: Access denied\n", LogTag)
	}

	// A PRO brigade of a person the partner already knows (one billing user
	// per Telegram id for life) cannot get a user of its own: the brigade is
	// bound to the holder and no reserve is posted (billinguser, patch 031).
	// VIP reservations keep the old path; any failure here falls back to it.
	reserve := true

	if !cfg.mock {
		if bound, why := bindToHolder(ctx, db, brigadeID, userIdentity); bound {
			reserve = false

			fmt.Fprintf(os.Stderr, "%s: %s\n", LogTag, why)
		} else if why != "" {
			fmt.Fprintf(os.Stderr, "%s: %s\n", LogTag, why)
		}
	}

	if !cfg.mock && reserve {
		c := &http.Client{
			Timeout:   30 * time.Second,
			Transport: NewBearerAuthTransport(&cfg.jwtIssuer, nil),
		}

		payload, err := json.Marshal(vipReservePayload{
			UserID:       brigadeID,
			UserIdentity: userIdentity,
		})
		if err != nil {
			fatal(w, jout, "%s: Can't marshal payload: %s\n", LogTag, err)
		}

		vipURL := fmt.Sprintf("https://%s/partner_api/reserve", cfg.vipEndpoint)
		fmt.Fprintf(os.Stderr, "%s: VIP Endpoint: %s\n", LogTag, vipURL)

		vipReq, err := http.NewRequestWithContext(ctx, http.MethodPost, vipURL, bytes.NewReader(payload))
		if err != nil {
			fatal(w, jout, "%s: Can't build VIP request: %s\n", LogTag, err)
		}

		vipReq.Header.Set("Content-Type", "application/json")

		resp, err := c.Do(vipReq)
		if err != nil {
			fatal(w, jout, "%s: VIP server unreachable: %s\n", LogTag, err)
		}

		defer resp.Body.Close()

		body, err := io.ReadAll(resp.Body)
		if err != nil {
			fatal(w, jout, "%s: Can't read VIP response: %s\n", LogTag, err)
		}

		if resp.StatusCode != http.StatusOK {
			fatal(w, jout, "%s: VIP server error: %s\n", LogTag, body)
		}

		var vipResp vipReserveResponse
		if err := json.Unmarshal(body, &vipResp); err != nil {
			fatal(w, jout, "%s: Can't parse VIP response: %s\n", LogTag, err)
		}

		if vipResp.Result != "success" {
			fatal(w, jout, "%s: VIP server result: %s\n", LogTag, vipResp.Result)
		}
	}

	switch jout {
	case true:
		payload, err := json.Marshal(reserveResponse{OK: true})
		if err != nil {
			fatal(w, jout, "%s: Can't marshal answer: %s\n", LogTag, err)
		}

		if _, err := w.Write(payload); err != nil {
			fatal(w, jout, "%s: Can't write answer: %s\n", LogTag, err)
		}
	default:
		if _, err := fmt.Fprintln(w, "OK"); err != nil {
			log.Fatalf("%s: Can't print OK: %s\n", LogTag, err)
		}
	}
}

func parseArgs() ([]byte, uuid.UUID, string, bool, bool, config, error) {
	cfg := config{}

	vipEndpoint := os.Getenv("VIP_ENDPOINT")
	if vipEndpoint == "" {
		vipEndpoint = defaultVipEndpoint
	}

	cfg.vipEndpoint = vipEndpoint

	dbURL := os.Getenv("DB_URL")
	if dbURL == "" {
		dbURL = defaultDatabaseURL
	}

	cfg.dbURL = dbURL

	schema := os.Getenv("BRIGADES_ADMIN_SCHEMA")
	if schema == "" {
		schema = defaultBrigadesSchema
	}

	cfg.schema = schema

	// MOCK env var is the primary control (set by ckvip-stage.env on stage).
	// The -mock flag is an additional override for ad-hoc use.
	cfg.mock = os.Getenv("MOCK") == "true"

	chunked := flag.Bool("ch", false, "chunked output")
	jout := flag.Bool("j", false, "json output")
	mock := flag.Bool("mock", false, "mock mode")

	flag.Parse()

	cfg.mock = cfg.mock || *mock

	if !cfg.mock {
		sysUser, err := user.Current()
		if err != nil {
			return nil, uuid.Nil, "", false, false, cfg, fmt.Errorf("user: %w", err)
		}

		vipPrivkeyFn := filepath.Join(keydeskJwtDefaultDir, keydeskJwtPrivkeyFileName)
		if _, err := os.Stat(vipPrivkeyFn); err != nil {
			vipPrivkeyFn = filepath.Join(sysUser.HomeDir, keydeskJwtPrivkeyFileName)
			if _, err := os.Stat(vipPrivkeyFn); err != nil {
				p, err := os.Executable()
				if err != nil {
					return nil, uuid.Nil, "", false, false, cfg, fmt.Errorf("get executable path: %w", err)
				}

				vipPrivkeyFn = filepath.Join(filepath.Dir(p), etcSubdir, keydeskJwtPrivkeyFileName)
				if _, err := os.Stat(vipPrivkeyFn); err != nil {
					return nil, uuid.Nil, "", false, false, cfg, fmt.Errorf("stat jwt privkey %s: %w", vipPrivkeyFn, err)
				}
			}
		}

		signingMethod, jwtPrivkey, _, keyID, err := jwtsvc.ReadPrivateSSHKey(vipPrivkeyFn)
		if err != nil {
			return nil, uuid.Nil, "", false, false, cfg, fmt.Errorf("read jwt private key: %w", err)
		}

		opts := jwtsvc.KeydeskTokenOptions{
			Issuer:        "ministry",
			Subject:       reserveSubject,
			Audience:      []string{"ministry", "socket"},
			SigningMethod:  signingMethod,
			VipURL:        vipEndpoint,
		}

		cfg.jwtIssuer = jwtsvc.NewKeydeskTokenIssuer(jwtPrivkey, keyID, opts)
	}

	if flag.NArg() != 3 {
		return nil, uuid.Nil, "", false, false, cfg, fmt.Errorf("args: %w", errInvalidArgs)
	}

	tokenRaw := flag.Arg(0)
	token := make([]byte, base64.URLEncoding.WithPadding(base64.NoPadding).DecodedLen(len(tokenRaw)))

	n, err := base64.URLEncoding.WithPadding(base64.NoPadding).Decode(token, []byte(tokenRaw))
	if err != nil {
		return nil, uuid.Nil, "", false, false, cfg, fmt.Errorf("token: %w", err)
	}

	token = token[:n]

	brigadeID, err := uuid.Parse(flag.Arg(1))
	if err != nil {
		return nil, uuid.Nil, "", false, false, cfg, fmt.Errorf("brigade_id: %w", err)
	}

	userIdentity := flag.Arg(2)
	if userIdentity == "" {
		return nil, uuid.Nil, "", false, false, cfg, fmt.Errorf("user_identity: %w", errInvalidArgs)
	}

	return token, brigadeID, userIdentity, *chunked, *jout, cfg, nil
}

const sqlIsProBrigade = `
SELECT EXISTS (SELECT 1 FROM head.brigadier_pro WHERE brigade_id = $1)
`

// bindToHolder: the billing user id the bot sends is the brigade's own
// (obfuscated) id; the brigade behind it is a PRO brigade when it has a PRO
// row. For such a brigade the partner is asked who holds the Telegram id
// (billing admin API, PRO_ADMIN_TOKEN of ckpro.env): another user means the
// brigade lives there from now on and the reserve is skipped. Returns whether
// the reserve is skipped and a line for the log ("" when there is nothing to
// say). Any failure keeps the old behaviour: reserve as before.
func bindToHolder(ctx context.Context, db *pgxpool.Pool, userID uuid.UUID, telegramID string) (bool, string) {
	pcfg, err := partner.ConfigFromEnv()
	if err != nil {
		return false, "billing user lookup skipped: partner config: " + err.Error()
	}

	if pcfg.IssueStyle() != partner.IssueStyleAdmin {
		return false, ""
	}

	brigadeID := pcfg.UserID(userID) // the obfuscation is an involution

	var pro bool
	if err := db.QueryRow(ctx, sqlIsProBrigade, brigadeID).Scan(&pro); err != nil {
		return false, "billing user lookup skipped: pro row: " + err.Error()
	}

	if !pro {
		return false, ""
	}

	client, err := partner.New(pcfg, nil)
	if err != nil {
		return false, "billing user lookup skipped: partner client: " + err.Error()
	}

	r, err := billinguser.Resolve(ctx, db, pcfg, client, brigadeID, telegramID, billinguser.SourceReserve)
	if err != nil {
		return false, "billing user lookup failed, reserving as before: " + err.Error()
	}

	switch {
	case r.Bound && r.Learned:
		return true, fmt.Sprintf("brigade %s bound to billing user %s (the Telegram id's holder), reserve skipped", brigadeID, r.User)
	case r.Bound:
		return true, fmt.Sprintf("brigade %s lives on billing user %s, reserve skipped", brigadeID, r.User)
	case r.Exists:
		return true, fmt.Sprintf("brigade %s already has its billing user %s, reserve skipped", brigadeID, r.User)
	default:
		return false, ""
	}
}
