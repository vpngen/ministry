// proreq - the ministry's poll for PRO key requests that keydesks spool on
// their nodes (PRO_STATE_TRIAL.md 10; timer vg-proreq every 10 s). For every
// realm hosting active (trial or paid) PRO brigades it runs "prorequests -uuid <brigade>..." on
// the realm (dc-mgmt pro-requests -> keydesk pro_requests.sh on each node)
// and feeds every returned request to "prokey -node -realm <realm> -j" on
// this host: the same checks, limits, journal and partner call as a request
// that came straight from a node. Only the existing directions are used
// (ministry -> realm -> node); nothing new listens anywhere.
//
//	proreq [-s]   env: DB_URL, SSH_KEY (as ckpro), PRO_REQ_PROKEY (default /opt/vg-head-vpnapi/prokey),
//	              PRO_REQ_MAX (requests per run, default 20)
//
// Silent (-s) prints nothing when there is nothing to do, so the journal is
// not flooded by a 10-second timer; errors and every processed request are
// always logged.
package main

import (
	"bytes"
	"context"
	"encoding/base32"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/vpngen/ministry/internal/core"
	"github.com/vpngen/ministry/internal/pgsql"
	sshVng "github.com/vpngen/ministry/internal/ssh"
	"golang.org/x/crypto/ssh"
)

const (
	defaultDatabaseURL   = "postgresql:///vgdept"
	defaultProkeyPath    = "/opt/vg-head-vpnapi/prokey"
	defaultMaxPerRun     = 20
	sshkeyDefaultPath    = "/etc/vgdept"
	sshkeyRemoteUsername = "_valera_" // realm dispatcher user, as ckpro / ckvip
	runTimeout           = 60 * time.Second
	prokeyTimeout        = 40 * time.Second
	defaultLogTag        = "proreq"
)

var LogTag = setLogTag()

func setLogTag() string {
	executable, err := os.Executable()
	if err != nil {
		return defaultLogTag
	}

	return filepath.Base(executable)
}

// active PRO brigades (trial or paid, decision 39: a trial issues keys too) that still exist
const sqlPaidBrigades = `
SELECT bp.brigade_id
FROM head.brigadier_pro bp
LEFT JOIN head.deleted_brigadiers d ON d.brigade_id = bp.brigade_id
WHERE bp.state IN ('trial', 'paid') AND d.brigade_id IS NULL
`

type config struct {
	dbURL      string
	sshKeyFile string
	prokey     string
	maxPerRun  int
	silent     bool
}

// realmGroup: one realm and the active PRO brigades living there.
type realmGroup struct {
	realmID  uuid.UUID
	addr     netip.AddrPort
	brigades map[uuid.UUID]struct{}
}

// nodeRequest is one entry of the realm's answer (keydesk pro_requests.sh).
type nodeRequest struct {
	BrigadeID string `json:"brigade_id"` // base32, as nodes name brigades
	Kind      string `json:"kind"`
	RequestID string `json:"request_id"`
	CreatedAt string `json:"created_at"`
	ControlIP string `json:"control_ip,omitempty"`
	// Action "" / issue: a new key of Kind; revoke: switch the partner key
	// GoodID off (decision 39, the brigadier's own switch-off from the keydesk).
	Action string `json:"action,omitempty"`
	GoodID string `json:"good_id,omitempty"`
}

type realmAnswer struct {
	Code     int           `json:"code"`
	Status   string        `json:"status"`
	Requests []nodeRequest `json:"requests"`
	Errors   []string      `json:"errors"`
}

// prokeyRequest is the stdin of prokey -node.
type prokeyRequest struct {
	BrigadeID string `json:"brigade_id"`
	Kind      string `json:"kind,omitempty"`
	RequestID string `json:"request_id"`
	Action    string `json:"action,omitempty"`
	GoodID    string `json:"good_id,omitempty"`
}

type prokeyAnswer struct {
	Code    int    `json:"code"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

func main() {
	silent := flag.Bool("s", false, "silent: print nothing when there is nothing to do")
	flag.Parse()

	cfg, err := readConfig(*silent)
	if err != nil {
		log.Fatalf("%s: config: %s\n", LogTag, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), runTimeout)
	defer cancel()

	db, err := pgsql.CreateDBPool(cfg.dbURL)
	if err != nil {
		log.Fatalf("%s: db: %s\n", LogTag, err)
	}
	defer db.Close()

	sshconf, err := sshVng.CreateSSHConfig(cfg.sshKeyFile, sshkeyRemoteUsername, sshVng.SSHDefaultTimeOut)
	if err != nil {
		log.Fatalf("%s: ssh config: %s\n", LogTag, err)
	}

	groups, err := paidRealms(ctx, db)
	if err != nil {
		log.Fatalf("%s: %s\n", LogTag, err)
	}

	if len(groups) == 0 {
		if !cfg.silent {
			log.Printf("%s: no active PRO brigades, nothing to poll\n", LogTag)
		}

		return
	}

	processed := 0

	for _, g := range groups {
		if processed >= cfg.maxPerRun {
			break
		}

		answer, err := askRealm(ctx, sshconf, g)
		if err != nil {
			log.Printf("%s: realm %s (%s): %s\n", LogTag, g.realmID, g.addr, err)

			continue
		}

		for _, e := range answer.Errors {
			log.Printf("%s: realm %s: node error: %s\n", LogTag, g.realmID, e)
		}

		for _, req := range answer.Requests {
			if processed >= cfg.maxPerRun {
				log.Printf("%s: realm %s: %d requests per run reached, the rest waits for the next poll\n", LogTag, g.realmID, cfg.maxPerRun)

				break
			}

			processed++

			brigade, err := brigadeFromBase32(req.BrigadeID)
			if err != nil {
				log.Printf("%s: realm %s: request %s: %s\n", LogTag, g.realmID, req.RequestID, err)

				continue
			}

			if _, ok := g.brigades[brigade]; !ok {
				log.Printf("%s: realm %s: request %s names brigade %s, which is not an active PRO brigade of this realm; skipped\n", LogTag, g.realmID, req.RequestID, brigade)

				continue
			}

			what := req.Kind
			if req.Action == "revoke" {
				what = "revoke " + req.GoodID
			}

			a, err := runProkey(ctx, cfg.prokey, g.realmID, prokeyRequest{BrigadeID: brigade.String(), Kind: req.Kind, RequestID: req.RequestID, Action: req.Action, GoodID: req.GoodID})
			if err != nil {
				log.Printf("%s: realm %s brigade %s %s request %s: prokey: %s\n", LogTag, g.realmID, brigade, what, req.RequestID, err)

				continue
			}

			log.Printf("%s: realm %s brigade %s %s request %s (from %s): %d %s %s\n",
				LogTag, g.realmID, brigade, what, req.RequestID, req.ControlIP, a.Code, a.Status, a.Message)
		}
	}

	if processed == 0 && !cfg.silent {
		log.Printf("%s: %d realms polled, no requests\n", LogTag, len(groups))
	}
}

func readConfig(silent bool) (config, error) {
	cfg := config{dbURL: os.Getenv("DB_URL"), prokey: strings.TrimSpace(os.Getenv("PRO_REQ_PROKEY")), maxPerRun: defaultMaxPerRun, silent: silent}

	if cfg.dbURL == "" {
		cfg.dbURL = defaultDatabaseURL
	}

	if cfg.prokey == "" {
		cfg.prokey = defaultProkeyPath
	}

	if v := strings.TrimSpace(os.Getenv("PRO_REQ_MAX")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return cfg, fmt.Errorf("PRO_REQ_MAX %q: want a positive integer", v)
		}

		cfg.maxPerRun = n
	}

	fn, err := sshVng.LookupForSSHKeyfile(os.Getenv("SSH_KEY"), sshkeyDefaultPath)
	if err != nil {
		return cfg, fmt.Errorf("lookup for ssh key: %w", err)
	}

	cfg.sshKeyFile = fn

	return cfg, nil
}

// paidRealms groups the active PRO brigades (trial or paid) by their (active) realm, sorted by realm id.
func paidRealms(ctx context.Context, db *pgxpool.Pool) ([]realmGroup, error) {
	rows, err := db.Query(ctx, sqlPaidBrigades)
	if err != nil {
		return nil, fmt.Errorf("paid brigades: %w", err)
	}

	var ids []uuid.UUID

	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			rows.Close()

			return nil, fmt.Errorf("paid brigades: %w", err)
		}

		ids = append(ids, id)
	}

	rows.Close()

	byRealm := map[uuid.UUID]*realmGroup{}

	for _, id := range ids {
		tx, err := db.Begin(ctx)
		if err != nil {
			return nil, fmt.Errorf("begin: %w", err)
		}

		realmID, addr, active, err := core.FetchBrigadeRealm(ctx, tx, id)
		tx.Rollback(ctx)

		if err != nil {
			log.Printf("%s: brigade %s: realm: %s\n", LogTag, id, err)

			continue
		}

		if !active {
			continue
		}

		g, ok := byRealm[realmID]
		if !ok {
			g = &realmGroup{realmID: realmID, addr: addr, brigades: map[uuid.UUID]struct{}{}}
			byRealm[realmID] = g
		}

		g.brigades[id] = struct{}{}
	}

	out := make([]realmGroup, 0, len(byRealm))
	for _, g := range byRealm {
		out = append(out, *g)
	}

	sort.Slice(out, func(i, j int) bool { return out[i].realmID.String() < out[j].realmID.String() })

	return out, nil
}

// realmCommand is the dispatcher line for one realm: every uuid was parsed, so the line is safe.
func realmCommand(g realmGroup) string {
	ids := make([]string, 0, len(g.brigades))
	for id := range g.brigades {
		ids = append(ids, id.String())
	}

	sort.Strings(ids)

	var b strings.Builder

	b.WriteString("prorequests")

	for _, id := range ids {
		b.WriteString(" -uuid ")
		b.WriteString(id)
	}

	return b.String()
}

// askRealm polls one realm. The realm's stderr goes to the journal only when
// the call failed or brought requests or node errors: an idle poll is silent.
func askRealm(ctx context.Context, sshconf *ssh.ClientConfig, g realmGroup) (*realmAnswer, error) {
	out, stderr, err := callRealmOutput(ctx, sshconf, g.addr, realmCommand(g))
	if err != nil {
		logLines(stderr)

		return nil, err
	}

	a, err := parseRealmAnswer(out)
	if err != nil || len(a.Requests) > 0 || len(a.Errors) > 0 {
		logLines(stderr)
	}

	return a, err
}

func parseRealmAnswer(out []byte) (*realmAnswer, error) {
	var a realmAnswer
	if err := json.Unmarshal(bytes.TrimSpace(out), &a); err != nil {
		return nil, fmt.Errorf("realm answer: %w: %.200s", err, out)
	}

	if a.Code != 200 {
		return nil, fmt.Errorf("realm answered %d %s", a.Code, a.Status)
	}

	return &a, nil
}

func brigadeFromBase32(s string) (uuid.UUID, error) {
	raw, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.TrimSpace(s))
	if err != nil {
		return uuid.Nil, fmt.Errorf("brigade id %q: %w", s, err)
	}

	id, err := uuid.FromBytes(raw)
	if err != nil {
		return uuid.Nil, fmt.Errorf("brigade id %q: %w", s, err)
	}

	return id, nil
}

// runProkey hands one request to prokey -node exactly as a node would over
// the forced command: JSON on stdin, JSON answer on stdout.
func runProkey(ctx context.Context, path string, realmID uuid.UUID, req prokeyRequest) (*prokeyAnswer, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, prokeyTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, path, "-node", "-realm", realmID.String(), "-j")
	cmd.Stdin = bytes.NewReader(append(payload, '\n'))

	var out, errOut bytes.Buffer

	cmd.Stdout = &out
	cmd.Stderr = &errOut

	runErr := cmd.Run()

	for _, line := range strings.Split(strings.TrimSpace(errOut.String()), "\n") {
		if line != "" {
			fmt.Fprintf(os.Stderr, "%s: | %s\n", LogTag, line)
		}
	}

	var a prokeyAnswer
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &a); err != nil {
		if runErr != nil {
			return nil, fmt.Errorf("%w: %.200s", runErr, out.String())
		}

		return nil, fmt.Errorf("answer: %w: %.200s", err, out.String())
	}

	var exitErr *exec.ExitError
	if runErr != nil && !errors.As(runErr, &exitErr) {
		return nil, runErr
	}

	return &a, nil
}
