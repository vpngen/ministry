// prokey - PRO socket keys for the bot: an extra key on the brigadier's
// request and the included set right after a claim.
//
// Called by the bot over SSH (ssh_command.sh):
//
//	prokey -ch -j -tgid <telegram id XOR cover> -tg <telegram id> -bid <obfuscated brigade id> [-kind basic|unlim] [-request <id>]
//	prokey -ch -j -tgid <telegram id XOR cover> -tg <telegram id> -bid <obfuscated brigade id> -included
//
// The chat must own the brigade (head.pro_telegram_ids, covered id); without
// -bid the chat's only PRO brigade is taken. An extra key needs state paid or
// trial, within the cap of the kind: a trial holds at most PRO_TRIAL_MAX_BASIC
// / _UNLIM keys per kind beyond the included set, free (decision 39); a paid
// brigade (a VIP upgrade too) at most PRO_PAID_MAX_BASIC / _UNLIM keys per
// kind in all, the included set counted (Yusup, 2026-12-24: 200 and 200).
// The request rate limits PRO_KEY_ISSUE_MINUTES and PRO_KEY_ISSUES_PER_DAY
// are off by default since 2026-12-24 (0; a value turns them on again), and
// the cap of internal/prokeys applies. The included set (PRO_INCLUDED_KEYS keys of
// PRO_INCLUDED_KIND, Unlim by Nataliia's decision of 2026-12-19) is issued
// once per brigade in state trial or paid, journal event keys_included, so a
// retry never doubles it. Keys are created through the billing admin API
// (internal/partner, PRO_ADMIN_TOKEN) by the raw Telegram id the bot passes;
// that id is used for the partner calls only and is kept nowhere. The ministry
// key never leaves the host. Contract: embassy-tgbot/context/PRO_STATE_TRIAL.md 8.8.
//
// Node mode (keydesk nodes, behind the forced command cmd/sshcmd/prokey_node.sh):
//
//	prokey -node -realm <realm id> -j   < {"brigade_id":"<brigade id>","kind":"basic|unlim","request_id":"<id>"}
//
// No chat identity: the brigade must live in the realm bound to the node's SSH
// key (the forced command's argument), extra keys only (state paid or trial),
// the same per-brigade caps and limits plus PRO_KEY_REALM_PER_HOUR for all
// brigades of the node together; the billing user is found by the brigade's own user id
// (prokeys.IssueKeyForBrigade), so no Telegram id travels. The brigade id is
// the real one (the node helper takes it from the brigade's unix user), the
// answer prints it obfuscated as everywhere. Nothing the node sends is ever
// interpreted by a shell. Contract: PRO_STATE_TRIAL.md 10.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http/httputil"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/vpngen/ministry/internal/partner"
	"github.com/vpngen/ministry/internal/pgsql"
)

const (
	defaultDatabaseURL   = "postgresql:///vgdept"
	defaultIncludedKeys  = 3   // PRO_INCLUDED_KEYS, decision 24
	defaultIssueMinutes  = 0   // PRO_KEY_ISSUE_MINUTES: one extra-key request per brigade per this interval; 0 = off (Yusup, 2026-12-24: the caps per kind bound a brigade instead)
	defaultIssuesPerDay  = 0   // PRO_KEY_ISSUES_PER_DAY: extra-key requests per brigade per 24 h; 0 = off (same decision)
	defaultRealmPerHour  = 300 // PRO_KEY_REALM_PER_HOUR: node mode, extra-key requests of all brigades of one node per hour (0 = off); a backstop against a stolen node key, far above honest use
	defaultTrialMaxBasic = 20  // PRO_TRIAL_MAX_BASIC: Basic keys beyond the included set a trial may hold (decision 39; 0 = none in trial)
	defaultTrialMaxUnlim = 20  // PRO_TRIAL_MAX_UNLIM: the same for Unlim
	defaultPaidMaxBasic  = 200 // PRO_PAID_MAX_BASIC: Basic keys a paid brigade may hold in all, the included set counted (Yusup, 2026-12-24; 0 = no extra keys)
	defaultPaidMaxUnlim  = 200 // PRO_PAID_MAX_UNLIM: the same for Unlim
	defaultLogTag        = "prokey"
)

// Statuses of the answer (code in the comment).
const (
	statusIssued          = "issued"            // 200: an extra key was created
	statusIncluded        = "included"          // 200: the included set is complete (issued may be 0)
	statusRevoked         = "revoked"           // 200: the key is switched off at the partner (or was already)
	statusBadArgs         = "bad_args"          // 400
	statusNotOwner        = "not_owner"         // 403: the chat does not own the brigade / has no PRO brigade
	statusNotFound        = "not_found"         // 404: no PRO row
	statusNotPaid         = "not_paid"          // 409: extra keys and the included set need state trial or paid
	statusDuplicate       = "duplicate_request" // 409: the request id was used before
	statusDeleted         = "deleted"           // 410
	statusNoBillingUser   = "no_billing_user"   // 422: reserve the brigade first
	statusBillingMismatch = "billing_mismatch"  // 422: the Telegram id belongs to another billing user
	statusCapReached      = "cap_reached"       // 423: PRO_MAX_ACTIVE_KEYS, or the trial cap of the kind (max says which)
	statusRateLimited     = "rate_limited"      // 429, until says when
	statusPartnerError    = "partner_error"     // 502
	statusPartnerOff      = "partner_off"       // 503: PRO_ADMIN_TOKEN / products not configured
	statusError           = "error"             // 500
)

var (
	LogTag = setLogTag()

	errInvalidArgs = errors.New("invalid args")
)

func setLogTag() string {
	executable, err := os.Executable()
	if err != nil {
		return defaultLogTag
	}

	return filepath.Base(executable)
}

type answer struct {
	Code      int    `json:"code"`
	Status    string `json:"status"`
	Message   string `json:"message,omitempty"`
	BrigadeID string `json:"brigade_id,omitempty"` // obfuscated, like protrial
	Kind      string `json:"kind,omitempty"`       // basic | unlim
	KeyName   string `json:"key_name,omitempty"`   // the partner's key name (VPN_<n>_<ts>)
	Stored    bool   `json:"stored,omitempty"`     // the goods list already carries the new key
	Active    int    `json:"active,omitempty"`     // active partner keys of the brigade after the call
	Issued    int    `json:"issued,omitempty"`     // included: keys created by this call
	Had       int    `json:"had,omitempty"`        // included: keys that were already there
	Until     string `json:"until,omitempty"`      // rate_limited: next request allowed at, RFC 3339
	Max       int    `json:"max,omitempty"`        // cap_reached in trial: the cap of the kind that was hit
}

type args struct {
	tgid     int64  // covered Telegram id, as the bot sends it everywhere
	tg       string // raw Telegram id, for the billing admin API only
	bid      uuid.UUID
	included bool
	kind     string
	request  string
	chunked  bool
	jout     bool
	node     bool      // node mode: no chat, realm-bound
	realm    uuid.UUID // node mode: the realm of the calling node's SSH key
	action   string    // node mode: issue (default) | revoke
	goodID   string    // node mode, revoke: the partner good to switch off
}

type config struct {
	dbURL         string
	obfsUUID      uuid.UUID
	included      int
	includedKind  string // PRO_INCLUDED_KIND: unlim (default, Nataliia 2026-12-19: "все анлим") | basic
	issueEvery    time.Duration
	issuesPerDay  int
	realmPerHour  int // node mode only
	trialMaxBasic int // extra Basic keys a trial may hold, free (decision 39)
	trialMaxUnlim int // extra Unlim keys a trial may hold, free
	paidMaxBasic  int // Basic keys a paid brigade may hold in all (2026-12-24)
	paidMaxUnlim  int // Unlim keys a paid brigade may hold in all
}

func main() {
	var w io.WriteCloser

	a, err := parseArgs()
	if err != nil {
		if !a.node {
			log.Fatalf("%s: Can't parse args: %s\n", LogTag, err)
		}

		// a node gets an answer it can show, not a dead connection
		writeAnswer(os.Stdout, a.jout, answer{Code: 400, Status: statusBadArgs, Message: "bad request: " + err.Error()})
		log.Printf("%s: node %s: 400 %s: %s\n", LogTag, a.realm, statusBadArgs, err)

		return
	}

	switch a.chunked {
	case true:
		w = httputil.NewChunkedWriter(os.Stdout)
		defer w.Close()
	default:
		w = os.Stdout
	}

	cfg, err := readConfigs()
	if err != nil {
		fatal(w, a.jout, "%s: Can't read configs: %s\n", LogTag, err)
	}

	db, err := pgsql.CreateDBPool(cfg.dbURL)
	if err != nil {
		fatal(w, a.jout, "%s: Can't create db pool: %s\n", LogTag, err)
	}

	ctx := context.Background()

	pcfg, err := partner.ConfigFromEnv()
	if err != nil {
		fatal(w, a.jout, "%s: partner config: %s\n", LogTag, err)
	}

	var p *partner.Client

	if pcfg.Enabled() && pcfg.IssueStyle() == partner.IssueStyleAdmin {
		p, err = partner.New(pcfg, nil)
		if err != nil {
			fatal(w, a.jout, "%s: partner client: %s\n", LogTag, err)
		}
	}

	var answ answer

	if p == nil {
		answ = answer{Code: 503, Status: statusPartnerOff, Message: "key creation is not configured (PRO_PRODUCT_* / PRO_ADMIN_TOKEN)"}
	} else {
		answ = run(ctx, db, p, cfg, a, time.Now().UTC())
	}

	who := fmt.Sprintf("chat %d", a.tgid)
	if a.node {
		who = "node " + a.realm.String()
	}

	log.Printf("%s: %s brigade %s: %d %s %s\n", LogTag, who, answ.BrigadeID, answ.Code, answ.Status, answ.Message)

	writeAnswer(w, a.jout, answ)
}

func parseArgs() (args, error) {
	chunked := flag.Bool("ch", false, "chunked output")
	jsonOut := flag.Bool("j", false, "json output")
	tgid := flag.Int64("tgid", 0, "telegram id (covered, as the bot sends it): owns the brigade")
	tg := flag.String("tg", "", "telegram id (raw): the billing admin API is keyed by it; used for the calls only")
	bid := flag.String("bid", "", "brigade id (obfuscated); default: the chat's only PRO brigade")
	included := flag.Bool("included", false, "issue the included set once (trial or paid) instead of an extra key")
	kind := flag.String("kind", partner.KindBasic, "basic | unlim (extra key)")
	request := flag.String("request", "", "idempotency id of an extra-key request (default: a new uuid)")
	node := flag.Bool("node", false, "node mode: the request comes as JSON on stdin, no chat flags")
	realm := flag.String("realm", "", "node mode: realm id (uuid) bound to the calling node's SSH key")
	flag.Parse()

	if flag.NArg() != 0 {
		return args{}, fmt.Errorf("args: %w", errInvalidArgs)
	}

	if *node {
		a := args{node: true, chunked: *chunked, jout: *jsonOut}

		r, err := uuid.Parse(strings.TrimSpace(*realm))
		if err != nil || r == uuid.Nil {
			return a, fmt.Errorf("realm: %w", errInvalidArgs)
		}

		a.realm = r

		if *tgid != 0 || strings.TrimSpace(*tg) != "" || strings.TrimSpace(*bid) != "" || *included {
			return a, fmt.Errorf("node mode takes no chat flags: %w", errInvalidArgs)
		}

		if err := readNodeRequest(os.Stdin, &a); err != nil {
			return a, err
		}

		return a, nil
	}

	if *tgid == 0 {
		return args{}, fmt.Errorf("args: %w", errInvalidArgs)
	}

	rawTG := strings.TrimSpace(*tg)
	if rawTG == "" {
		return args{}, fmt.Errorf("tg: %w", errInvalidArgs)
	}

	if _, err := strconv.ParseInt(rawTG, 10, 64); err != nil {
		return args{}, fmt.Errorf("tg %q: %w", rawTG, errInvalidArgs)
	}

	a := args{tgid: *tgid, tg: rawTG, included: *included, kind: strings.ToLower(strings.TrimSpace(*kind)),
		request: strings.TrimSpace(*request), chunked: *chunked, jout: *jsonOut}

	if a.kind != partner.KindBasic && a.kind != partner.KindUnlim {
		return args{}, fmt.Errorf("kind %q: %w", *kind, errInvalidArgs)
	}

	if s := strings.TrimSpace(*bid); s != "" {
		id, err := uuid.Parse(s)
		if err != nil {
			return args{}, fmt.Errorf("bid %q: %w", s, errInvalidArgs)
		}

		a.bid = id
	}

	if a.request == "" {
		a.request = uuid.New().String()
	}

	return a, nil
}

func readConfigs() (config, error) {
	cfg := config{dbURL: os.Getenv("DB_URL"), included: defaultIncludedKeys, includedKind: partner.KindUnlim,
		issueEvery: defaultIssueMinutes * time.Minute, issuesPerDay: defaultIssuesPerDay, realmPerHour: defaultRealmPerHour,
		trialMaxBasic: defaultTrialMaxBasic, trialMaxUnlim: defaultTrialMaxUnlim,
		paidMaxBasic: defaultPaidMaxBasic, paidMaxUnlim: defaultPaidMaxUnlim}
	if cfg.dbURL == "" {
		cfg.dbURL = defaultDatabaseURL
	}

	obfsUUID, err := uuid.Parse(os.Getenv("OBFS_UUID"))
	if err != nil {
		return cfg, fmt.Errorf("parse obfs uuid: %w", err)
	}

	cfg.obfsUUID = partner.MaskObfs(obfsUUID)

	for _, k := range []struct {
		name string
		dst  *int
		min  int
	}{
		{"PRO_INCLUDED_KEYS", &cfg.included, 0},
		{"PRO_KEY_ISSUES_PER_DAY", &cfg.issuesPerDay, 0},
		{"PRO_KEY_REALM_PER_HOUR", &cfg.realmPerHour, 0},
		{"PRO_TRIAL_MAX_BASIC", &cfg.trialMaxBasic, 0},
		{"PRO_TRIAL_MAX_UNLIM", &cfg.trialMaxUnlim, 0},
		{"PRO_PAID_MAX_BASIC", &cfg.paidMaxBasic, 0},
		{"PRO_PAID_MAX_UNLIM", &cfg.paidMaxUnlim, 0},
	} {
		v := strings.TrimSpace(os.Getenv(k.name))
		if v == "" {
			continue
		}

		n, err := strconv.Atoi(v)
		if err != nil || n < k.min {
			return cfg, fmt.Errorf("%s %q: %w", k.name, v, errInvalidArgs)
		}

		*k.dst = n
	}

	if v := strings.ToLower(strings.TrimSpace(os.Getenv("PRO_INCLUDED_KIND"))); v != "" {
		if v != partner.KindBasic && v != partner.KindUnlim {
			return cfg, fmt.Errorf("PRO_INCLUDED_KIND %q: %w", v, errInvalidArgs)
		}

		cfg.includedKind = v
	}

	if v := strings.TrimSpace(os.Getenv("PRO_KEY_ISSUE_MINUTES")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return cfg, fmt.Errorf("PRO_KEY_ISSUE_MINUTES %q: %w", v, errInvalidArgs)
		}

		cfg.issueEvery = time.Duration(n) * time.Minute
	}

	return cfg, nil
}

func writeAnswer(w io.Writer, jout bool, answ answer) {
	if !jout {
		fmt.Fprintf(w, "%d %s", answ.Code, answ.Status)
		if answ.Message != "" {
			fmt.Fprintf(w, ": %s", answ.Message)
		}

		fmt.Fprintln(w)

		return
	}

	payload, err := json.Marshal(answ)
	if err != nil {
		log.Fatalf("%s: Can't marshal answer: %s\n", LogTag, err)
	}

	if _, err := w.Write(payload); err != nil {
		log.Fatalf("%s: Can't write answer: %s\n", LogTag, err)
	}
}

func fatal(w io.Writer, jout bool, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	writeAnswer(w, jout, answer{Code: 500, Status: statusError, Message: msg})
	log.Fatal(msg)
}
