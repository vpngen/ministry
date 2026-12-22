// procreate - a brand-new PRO brigade for a Telegram chat: the bot's «Хочу
// новую PRO-бригаду» after /getpro (Yusup, 2026-12-22). Where protrial adds
// PRO to a brigade the user already has, procreate makes the brigade and
// starts its trial in one go.
//
// Called by the bot over SSH (ssh_command.sh), the partner token last like
// createbrigade:
//
//	procreate -ch -j -tgid <telegram id XOR cover> -lang <ru|en> [-l <label> -lu <uuid> -lt <unix>] [-mock] <token>
//
// In order:
//  1. token -> partner (as createbrigade);
//  2. PRO_TRIALS_CLOSED=true or PRO_NEW_BRIGADES_CLOSED=true -> 423 closed;
//  3. one new PRO brigade per Telegram id, for good: a chat with any trial
//     claim (head.pro_trial_claims) gets 422 trial_used; a chat that owns a
//     live brigade (free, VIP or PRO) gets 409 has_brigade and is sent to
//     «I have a brigade»;
//  4. the realm's free PRO slots (get_free_slots -fp on the partner's realm,
//     PRO_REALM_ID pins one): at or below PRO_NEW_FLOOR (default 100) -> 507
//     no_slots, nothing is created. Paid moves onto the PRO servers must
//     always find room (decision 2026-12-22);
//  5. the brigade is created like createbrigade (name, six words, person)
//     and composed on that realm with "addbrigade -pro -pro-state trial
//     -pro-until <end>": the realm places it inside PRO_INTERNAL_NETWORKS
//     only and the node is PRO from its first second;
//  6. the trial is recorded as protrial records one (brigadier_pro trial,
//     finalizer false so ckpro relays proon and the realm gets its PRO mark,
//     pro_trial_claims, pro_telegram_ids, free_telegram_ids, the day-0 guide
//     push);
//  7. the answer is the createbrigade JSON (configs, name, words, person)
//     plus "pro": {brigade_id (obfuscated), state, until, days}.
//
// FREE_REGS_CLOSED does not apply: this is a PRO path with its own switch.
// Contract: embassy-tgbot/context/PRO_STATE_TRIAL.md decision 40.
package main

import (
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	dcmgmt "github.com/vpngen/dc-mgmt"
	"github.com/vpngen/keydesk/keydesk"
	"github.com/vpngen/ministry"
	"github.com/vpngen/ministry/internal/core"
	"github.com/vpngen/ministry/internal/pgsql"
	sshVng "github.com/vpngen/ministry/internal/ssh"
)

const (
	sshkeyRemoteUsername = "_valera_"
	sshkeyDefaultPath    = "/etc/vgdept"
)

const (
	defaultDatabaseURL    = "postgresql:///vgdept"
	defaultBrigadesSchema = "head"
	defaultTrialDays      = 14
	defaultFloor          = 100
	maxStartLabelLen      = 64
	brigadeCreationType   = "ssh_api_pro"
	stateTrial            = "trial"
)

var (
	errInvalidArgs      = errors.New("invalid args")
	ErrEmptyAccessToken = errors.New("token not specified")
	ErrLabelTooLong     = errors.New("label too long")
)

type args struct {
	chunked, jout bool
	tgid          int64
	lang          string
	label         string
	labelID       string
	firstVisit    int64
	mock          bool
	token         []byte
}

type config struct {
	dbURL     string
	schema    string
	obfsUUID  uuid.UUID
	trialDays int
	floor     int
	closed    bool
	realmID   uuid.UUID
}

func main() {
	var w io.WriteCloser

	a, err := parseArgs()
	if err != nil {
		log.Fatalf("%s: Can't parse args: %s\n", LogTag, err)
	}

	switch a.chunked {
	case true:
		w = httputil.NewChunkedWriter(os.Stdout)
		defer w.Close()
	default:
		w = os.Stdout
	}

	cfg, err := readConfigs(os.Getenv)
	if err != nil {
		fatal(w, a.jout, "%s: Can't read configs: %s\n", LogTag, err)
	}

	sshKeyFilename, err := sshVng.LookupForSSHKeyfile(os.Getenv("SSH_KEY"), sshkeyDefaultPath)
	if err != nil {
		fatal(w, a.jout, "%s: Can't find ssh key: %s\n", LogTag, err)
	}

	sshconf, err := sshVng.CreateSSHConfig(sshKeyFilename, sshkeyRemoteUsername, sshVng.SSHDefaultTimeOut)
	if err != nil {
		fatal(w, a.jout, "%s: Can't create ssh configs: %s\n", LogTag, err)
	}

	db, err := pgsql.CreateDBPool(cfg.dbURL)
	if err != nil {
		fatal(w, a.jout, "%s: Can't create db pool: %s\n", LogTag, err)
	}

	ctx := context.Background()

	partnerID, ok, err := checkToken(ctx, db, cfg.schema, a.token)
	if err != nil || !ok {
		if err != nil && !errors.Is(err, ErrAccessDenied) {
			fatal(w, a.jout, "%s: Can't check token: %s\n", LogTag, err)
		}

		writeAnswer(w, a.jout, errAnswer(http.StatusForbidden, statusDenied, "access denied"))

		return
	}

	if cfg.closed {
		writeAnswer(w, a.jout, errAnswer(http.StatusLocked, statusClosed, "new PRO brigades are closed"))

		return
	}

	used, err := trialUsed(ctx, db, a.tgid)
	if err != nil {
		fatal(w, a.jout, "%s: Can't check trial claims: %s\n", LogTag, err)
	}

	if used {
		writeAnswer(w, a.jout, errAnswer(http.StatusUnprocessableEntity, statusTrialUsed, "this Telegram id already ran a PRO trial"))

		return
	}

	owned, has, err := hasBrigade(ctx, db, a.tgid)
	if err != nil {
		fatal(w, a.jout, "%s: Can't check brigades of the chat: %s\n", LogTag, err)
	}

	if has {
		answ := errAnswer(http.StatusConflict, statusHasBrigade, "this Telegram id owns a brigade already")
		answ.Pro = &proInfo{BrigadeID: obfuscate(owned, cfg.obfsUUID).String()}
		writeAnswer(w, a.jout, answ)

		return
	}

	realmID, addr, err := core.SelectPartnerRealm(ctx, db, partnerID, cfg.realmID)
	if err != nil {
		if errors.Is(err, core.ErrNoRealm) {
			writeAnswer(w, a.jout, errAnswer(http.StatusInsufficientStorage, statusNoSlots, "no realm open for registrations"))

			return
		}

		fatal(w, a.jout, "%s: Can't select realm: %s\n", LogTag, err)
	}

	if !a.mock {
		free, err := core.RealmFreeProSlots(ctx, sshconf, LogTag, addr)
		if err != nil {
			fatal(w, a.jout, "%s: Can't count free PRO slots on realm %s: %s\n", LogTag, realmID, err)
		}

		if !aboveFloor(free, cfg.floor) {
			log.Printf("%s: realm %s: %d free PRO slots, floor %d: no new brigade\n", LogTag, realmID, free, cfg.floor)
			writeAnswer(w, a.jout, errAnswer(http.StatusInsufficientStorage, statusNoSlots,
				fmt.Sprintf("%d free PRO slots on the realm, floor %d", free, cfg.floor)))

			return
		}

		log.Printf("%s: realm %s: %d free PRO slots, floor %d\n", LogTag, realmID, free, cfg.floor)
	}

	now := time.Now().UTC()
	until := now.Add(time.Duration(cfg.trialDays) * 24 * time.Hour)

	brigadeID, mnemo, fullname, person, err := core.CreateBrigade(ctx, db, seedExtra, partnerID, brigadeCreationType, nil, "", a.label, a.labelID, a.firstVisit)
	if err != nil {
		fatal(w, a.jout, "%s: Can't create brigade: %s\n", LogTag, err)
	}

	var vpnconf *dcmgmt.Answer

	switch a.mock {
	case true:
		vpnconf, err = core.MockComposeBrigade(LogTag, brigadeID)
	default:
		vpnconf, err = core.ComposeBrigadeAt(ctx, db, sshconf, LogTag, realmID, addr,
			&core.ProCreate{State: stateTrial, Until: until}, false, brigadeID, fullname, person)
	}

	if err != nil {
		if errors.Is(err, core.ErrNoFreeSlots) {
			// The brigadier row stays without a realm, like a createbrigade
			// that failed on the realm; nothing PRO was written yet.
			log.Printf("%s: brigade %s: realm %s has no free PRO slot: %s\n", LogTag, brigadeID, realmID, err)
			writeAnswer(w, a.jout, errAnswer(http.StatusInsufficientStorage, statusNoSlots, "no free slot on the PRO servers"))

			return
		}

		fatal(w, a.jout, "%s: Can't compose brigade %s: %s\n", LogTag, brigadeID, err)
	}

	if err := recordTrial(ctx, db, brigadeID, a.tgid, a.lang, now, until); err != nil {
		// The brigade exists and its node is PRO; without the record ckpro
		// would never end the trial. Say so loudly.
		fatal(w, a.jout, "%s: brigade %s created on realm %s but the PRO trial could not be recorded: %s\n", LogTag, brigadeID, realmID, err)
	}

	answ := answer{
		Answer: ministry.Answer{
			Answer: dcmgmt.Answer{
				Answer: keydesk.Answer{
					Code:    http.StatusCreated,
					Desc:    http.StatusText(http.StatusCreated),
					Status:  keydesk.AnswerStatusSuccess,
					Configs: vpnconf.Answer.Configs,
				},
				KeydeskIPv6: vpnconf.KeydeskIPv6,
				FreeSlots:   vpnconf.FreeSlots,
			},
			Mnemo:  mnemo,
			Name:   fullname,
			Person: *person,
		},
		Pro: &proInfo{
			BrigadeID: obfuscate(brigadeID, cfg.obfsUUID).String(),
			State:     stateTrial,
			Until:     until.Format(time.RFC3339),
			Days:      cfg.trialDays,
		},
	}

	log.Printf("%s: brigade %s created on realm %s for tgid %d: trial until %s\n", LogTag, brigadeID, realmID, a.tgid, answ.Pro.Until)

	writeAnswer(w, a.jout, answ)
}

// aboveFloor - room for a new PRO brigade: strictly more free PRO slots
// than the floor (floor 0 = any free slot).
func aboveFloor(free, floor int) bool {
	return free > floor
}

func obfuscate(in, obfsUUID uuid.UUID) uuid.UUID {
	var out uuid.UUID
	for i := range 16 {
		out[i] = in[i] ^ obfsUUID[i]
	}

	return out
}

func parseArgs() (args, error) {
	chunked := flag.Bool("ch", false, "chunked output")
	jout := flag.Bool("j", false, "json output")
	tgid := flag.Int64("tgid", 0, "telegram id (covered, as the bot sends it)")
	lang := flag.String("lang", "ru", "user language: ru | en")
	label := flag.String("l", "", "start label")
	labelID := flag.String("lu", "", "start label UUID")
	labelTime := flag.Int64("lt", 0, "first visit (unix seconds)")
	mock := flag.Bool("mock", false, "mock brigade creation (no realm)")

	flag.Parse()

	a := args{chunked: *chunked, jout: *jout, tgid: *tgid, lang: *lang, label: *label, labelID: *labelID, firstVisit: *labelTime, mock: *mock}

	if a.tgid == 0 {
		return a, fmt.Errorf("-tgid: %w", errInvalidArgs)
	}

	if a.lang != "ru" && a.lang != "en" {
		return a, fmt.Errorf("-lang %q: %w", a.lang, errInvalidArgs)
	}

	if len(a.label) > maxStartLabelLen {
		return a, fmt.Errorf("label: %w", ErrLabelTooLong)
	}

	if a.labelID == "" {
		a.labelID = uuid.New().String()
	} else if _, err := uuid.Parse(a.labelID); err != nil {
		return a, fmt.Errorf("-lu: %w", err)
	}

	if a.firstVisit <= 0 {
		a.firstVisit = time.Now().Unix()
	}

	rest := flag.Args()
	if len(rest) < 1 {
		return a, fmt.Errorf("access token: %w", ErrEmptyAccessToken)
	}

	token := make([]byte, base64.URLEncoding.WithPadding(base64.NoPadding).DecodedLen(len(rest[0])))

	n, err := base64.URLEncoding.WithPadding(base64.NoPadding).Decode(token, []byte(rest[0]))
	if err != nil {
		return a, fmt.Errorf("access token: %w", err)
	}

	a.token = token[:n]

	return a, nil
}

// readConfigs - env: DB_URL, BRIGADES_ADMIN_SCHEMA, OBFS_UUID (required),
// PRO_TRIAL_DAYS (14), PRO_NEW_FLOOR (100), PRO_TRIALS_CLOSED /
// PRO_NEW_BRIGADES_CLOSED ("true" closes), PRO_REALM_ID (optional pin).
func readConfigs(getenv func(string) string) (config, error) {
	cfg := config{dbURL: getenv("DB_URL"), schema: getenv("BRIGADES_ADMIN_SCHEMA"), trialDays: defaultTrialDays, floor: defaultFloor}
	if cfg.dbURL == "" {
		cfg.dbURL = defaultDatabaseURL
	}

	if cfg.schema == "" {
		cfg.schema = defaultBrigadesSchema
	}

	obfsUUID, err := uuid.Parse(getenv("OBFS_UUID"))
	if err != nil {
		return cfg, fmt.Errorf("parse obfs uuid: %w", err)
	}

	obfsUUID[6] &= 0x0F
	obfsUUID[8] &= 0x3F
	cfg.obfsUUID = obfsUUID

	if v := strings.TrimSpace(getenv("PRO_TRIAL_DAYS")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return cfg, fmt.Errorf("PRO_TRIAL_DAYS %q: %w", v, errInvalidArgs)
		}

		cfg.trialDays = n
	}

	if v := strings.TrimSpace(getenv("PRO_NEW_FLOOR")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return cfg, fmt.Errorf("PRO_NEW_FLOOR %q: %w", v, errInvalidArgs)
		}

		cfg.floor = n
	}

	cfg.closed = strings.TrimSpace(getenv("PRO_TRIALS_CLOSED")) == "true" ||
		strings.TrimSpace(getenv("PRO_NEW_BRIGADES_CLOSED")) == "true"

	if v := strings.TrimSpace(getenv("PRO_REALM_ID")); v != "" {
		id, err := uuid.Parse(v)
		if err != nil {
			return cfg, fmt.Errorf("PRO_REALM_ID %q: %w", v, err)
		}

		cfg.realmID = id
	}

	return cfg, nil
}
