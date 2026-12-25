// protrial - claim the PRO free period for an existing brigade.
//
// Called by the bot over SSH (ssh_command.sh):
//
//	protrial -ch -j -tgid <telegram id XOR cover> -lang <ru|en> <base64 name> <base64 six words>
//
// The brigade is identified exactly like checkbrigadier (name + words). A regular
// brigade gets a trial of PRO_TRIAL_DAYS days (default 14); a brigade with an
// active VIP gets PRO at once with the first month free (state paid) and its
// prepaid VIP days left as credit for the invoices after it (the «VIP bank»,
// PRO_VIP_CREDIT_CENTS per 30 days, default 1000, 0 = off). Each
// brigade gets its free period once, and one Telegram id may run only one trial
// at a time. The node is switched by ckpro (finalizer = false until then).
// Contract: embassy-tgbot/context/PRO_STATE_TRIAL.md section 6.3.
package main

import (
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http/httputil"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/vpngen/ministry/internal/core"
	"github.com/vpngen/ministry/internal/pgsql"
)

const (
	defaultDatabaseURL = "postgresql:///vgdept"
	defaultTrialDays   = 14
)

var errInvalidArgs = errors.New("invalid args")

type config struct {
	dbURL          string
	obfsUUID       uuid.UUID
	trialDays      int
	closed         bool
	vipCreditCents int64 // the «VIP bank» per 30 prepaid VIP days, 0 = off
}

// defaultVIPCreditCents - 10 EUR a month (Yusup, 2026-12-25).
const defaultVIPCreditCents = 1000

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

	cfg, err := readConfigs()
	if err != nil {
		fatal(w, a.jout, "%s: Can't read configs: %s\n", LogTag, err)
	}

	db, err := pgsql.CreateDBPool(cfg.dbURL)
	if err != nil {
		fatal(w, a.jout, "%s: Can't create db pool: %s\n", LogTag, err)
	}

	ctx := context.Background()

	brigadeID, _, del, delTime, delReason, _, _, _, err := core.CheckBrigadier(ctx, db, seedExtra, a.name, a.mnemo, false)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeAnswer(w, a.jout, answer{Code: 404, Status: statusNotFound,
				Message: fmt.Sprintf("invalid name or words for brigadier %q", a.name)})

			return
		}

		fatal(w, a.jout, "%s: Can't find key: %s\n", LogTag, err)
	}

	outID := obfuscate(brigadeID, cfg.obfsUUID)

	if del {
		writeAnswer(w, a.jout, answer{Code: 410, Status: statusDeleted, BrigadeID: outID.String(),
			Message: fmt.Sprintf("brigade deleted: %s at %s", delReason, delTime.UTC().Format(time.RFC3339))})

		return
	}

	if cfg.closed {
		writeAnswer(w, a.jout, answer{Code: 423, Status: statusClosed, BrigadeID: outID.String(),
			Message: "PRO trials are closed"})

		return
	}

	now := time.Now().UTC()

	d, err := claim(ctx, db, brigadeID, a.tgid, a.lang, now, cfg.trialDays, cfg.vipCreditCents)
	if err != nil {
		if errors.Is(err, errNotProvisioned) {
			writeAnswer(w, a.jout, answer{Code: 423, Status: statusClosed, BrigadeID: outID.String(),
				Message: "brigade is not provisioned on any realm"})

			return
		}

		fatal(w, a.jout, "%s: Can't claim: %s\n", LogTag, err)
	}

	answ := answer{Code: d.Code, Status: d.Status, Message: d.Message, BrigadeID: outID.String(),
		State: d.State, Days: d.Days, VIP: d.VIP}
	if !d.Until.IsZero() {
		answ.Until = d.Until.UTC().Format(time.RFC3339)
	}

	log.Printf("%s: brigade %s: %d %s (state %s until %s)\n", LogTag, brigadeID, answ.Code, answ.Status, answ.State, answ.Until)

	writeAnswer(w, a.jout, answ)
}

func obfuscate(in, obfsUUID uuid.UUID) uuid.UUID {
	var out uuid.UUID
	for i := range 16 {
		out[i] = in[i] ^ obfsUUID[i]
	}

	return out
}

type args struct {
	name, mnemo string
	tgid        int64
	lang        string
	chunked     bool
	jout        bool
}

func parseArgs() (args, error) {
	chunked := flag.Bool("ch", false, "chunked output")
	jsonOut := flag.Bool("j", false, "json output")
	tgid := flag.Int64("tgid", 0, "telegram id (covered, as the bot sends it)")
	lang := flag.String("lang", "ru", "user language: ru | en")
	flag.Parse()

	if flag.NArg() != 2 {
		return args{}, fmt.Errorf("args: %w", errInvalidArgs)
	}

	if *tgid == 0 {
		return args{}, fmt.Errorf("tgid: %w", errInvalidArgs)
	}

	// implicit base64 decoding, matching checkbrigadier's arg convention
	name := flag.Arg(0)
	if buf, err := base64.StdEncoding.DecodeString(name); err == nil && utf8.Valid(buf) {
		name = string(buf)
	}

	mnemo := flag.Arg(1)
	if buf, err := base64.StdEncoding.DecodeString(mnemo); err == nil && utf8.Valid(buf) {
		mnemo = string(buf)
	}

	name = strings.Join(strings.Fields(strings.Replace(name, ",", " ", -1)), " ")
	mnemo = strings.Join(strings.Fields(strings.Replace(mnemo, ",", " ", -1)), " ")

	l := strings.ToLower(strings.TrimSpace(*lang))
	if l != "en" {
		l = "ru"
	}

	return args{name: name, mnemo: mnemo, tgid: *tgid, lang: l, chunked: *chunked, jout: *jsonOut}, nil
}

func readConfigs() (config, error) {
	cfg := config{dbURL: os.Getenv("DB_URL"), trialDays: defaultTrialDays, vipCreditCents: defaultVIPCreditCents}
	if cfg.dbURL == "" {
		cfg.dbURL = defaultDatabaseURL
	}

	obfsUUID, err := uuid.Parse(os.Getenv("OBFS_UUID"))
	if err != nil {
		return cfg, fmt.Errorf("parse obfs uuid: %w", err)
	}

	obfsUUID[6] &= 0x0F
	obfsUUID[8] &= 0x3F
	cfg.obfsUUID = obfsUUID

	if v := strings.TrimSpace(os.Getenv("PRO_TRIAL_DAYS")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return cfg, fmt.Errorf("PRO_TRIAL_DAYS %q: %w", v, errInvalidArgs)
		}

		cfg.trialDays = n
	}

	cfg.closed = strings.TrimSpace(os.Getenv("PRO_TRIALS_CLOSED")) == "true"

	if v := strings.TrimSpace(os.Getenv("PRO_VIP_CREDIT_CENTS")); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			return cfg, fmt.Errorf("PRO_VIP_CREDIT_CENTS %q: %w", v, errInvalidArgs)
		}

		cfg.vipCreditCents = n
	}

	return cfg, nil
}
