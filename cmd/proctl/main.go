// proctl - PRO state by hand on the ministry host (the "verbs for hands" of
// PRO_STATE_TRIAL.md item 3). Writes only head.brigadier_pro*, the node is
// switched by ckpro on its next run.
//
//	proctl proon  -id <uuid|base32> [-until <YYYY-MM-DD|RFC3339>] [-reason <text>]   manual paid PRO
//	proctl prooff -id <uuid|base32> -reason <text>                                   manual downgrade
//	proctl prokey -id <uuid|base32> -sync                                            pull the brigade's PRO goods from the partner into the keys table
//	proctl prokey -id <uuid|base32> -issue [-kind basic|unlim] [-tg <telegram id>]    create a key: billing admin API (PRO_ADMIN_TOKEN, needs -tg) or PRO_ISSUE_URL, then -sync
//	proctl prokey -id <uuid|base32> -list                                            list the keys
//	proctl prokey -revoke <key_id> [-reason <text>] [-local]                         revoke one key at the partner (-local: mark only)
//	proctl prokey -probe (-id <uuid|base32> | -user <partner user id>) [-tg <id>]    print the partner's goods, decoded; -tg checks the Telegram id's billing user; no database
//	proctl prokey -id <uuid|base32> -link <url> [-kind basic|unlim] [-note <text>]   store a link by hand (no partner)
//	proctl prostate -id <uuid|base32>                                                show state, keys, claims, card, billing user
//	proctl prouser  -id <uuid|base32> [-tg <telegram id> | -bind <user id> | -unbind] the brigade's billing user (billinguser): show, resolve, bind, unbind
//	proctl card -import <csv> [-pool <name>] [-batch <label>]                        load Generator Card links (CARDS.md); pool pro = the PRO hand-out
//	proctl card -stats | -list [-pool <name>] [-status free|given|disabled] [-limit n] [-full]   the pools
//	proctl card -give -id <uuid|base32>                                              hand a PRO-pool card to a brigade now
//	proctl card -gift -pool <name> (-tg <telegram id> | -ids <file>) [-n] [-direct -out <csv>]   campaign cards to a list of Telegram ids (TELEGRAM_ID_COVER)
//	proctl card -release <card_id>[,...] [-note <text>]                              direct hand-outs the bot could not deliver, back into the pool
//	proctl card -disable <card_id> [-note <text>]                                    take a free card out of its pool
//
// Env: DB_URL (default postgresql:///vgdept); the partner knobs of ckpro.env
// (PRO_PRODUCT_BASIC/UNLIM, OBFS_UUID, VIP_ENDPOINT, PRO_REVOKE_URL, PRO_ISSUE_URL)
// for -sync, -issue, -revoke and -probe.
package main

import (
	"context"
	"encoding/base32"
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/vpngen/ministry/internal/partner"
	"github.com/vpngen/ministry/internal/pgsql"
	"github.com/vpngen/ministry/internal/procards"
	"github.com/vpngen/ministry/internal/prokeys"
	"github.com/vpngen/ministry/internal/prostate"
	"github.com/vpngen/ministry/internal/socketkey"
)

const (
	LogTag             = "proctl"
	defaultDatabaseURL = "postgresql:///vgdept"
)

var errUsage = errors.New("usage")

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	dbURL := os.Getenv("DB_URL")
	if dbURL == "" {
		dbURL = defaultDatabaseURL
	}

	ctx := context.Background()

	db, err := pgsql.CreateDBPool(dbURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: Can't create db pool: %s\n", LogTag, err)
		os.Exit(1)
	}

	var runErr error

	switch os.Args[1] {
	case "proon":
		runErr = cmdProOn(ctx, db, os.Args[2:])
	case "prooff":
		runErr = cmdProOff(ctx, db, os.Args[2:])
	case "prokey":
		runErr = cmdProKey(ctx, db, os.Args[2:])
	case "prostate":
		runErr = cmdProState(ctx, db, os.Args[2:])
	case "card":
		runErr = cmdCard(ctx, db, os.Args[2:])
	case "prouser":
		runErr = cmdProUser(ctx, db, os.Args[2:])
	case "invoice":
		runErr = cmdInvoice(ctx, db, os.Args[2:])
	case "credit":
		runErr = cmdCredit(ctx, db, os.Args[2:])
	default:
		usage()
		os.Exit(2)
	}

	if runErr != nil {
		fmt.Fprintf(os.Stderr, "%s: %s\n", LogTag, runErr)
		if errors.Is(runErr, errUsage) {
			os.Exit(2)
		}

		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage:
  proctl proon    -id <uuid|base32> [-until <YYYY-MM-DD|RFC3339>] [-reason <text>]
  proctl prooff   -id <uuid|base32> -reason <text>
  proctl prokey   -id <uuid|base32> -sync
  proctl prokey   -id <uuid|base32> -issue [-kind basic|unlim] [-tg <telegram id>]
  proctl prokey   -id <uuid|base32> -included -tg <telegram id>
  proctl prokey   -id <uuid|base32> -list
  proctl prokey   -revoke <key_id> [-reason <text>] [-local]
  proctl prokey   -probe (-id <uuid|base32> | -user <partner user id>) [-tg <telegram id>]
  proctl prokey   -id <uuid|base32> -link <url> [-kind basic|unlim] [-note <text>]
  proctl prostate -id <uuid|base32>
  proctl prouser  -id <uuid|base32> [-tg <telegram id> | -bind <user id> | -unbind]
  proctl card     -import <csv> [-pool <name>] [-batch <label>]
  proctl card     -stats
  proctl card     -list [-pool <name>] [-status free|given|disabled] [-limit n] [-full]
  proctl card     -give -id <uuid|base32>
  proctl card     -gift -pool <name> (-tg <telegram id> | -ids <file>) [-n] [-direct -out <csv>]
  proctl card     -release <card_id>[,<card_id>...] [-note <text>]
  proctl card     -disable <card_id> [-note <text>]
  proctl invoice  -id <uuid|base32>
  proctl invoice  -paid <invoice_id> [-amount <cents>] [-ref <text>] [-note <text>]
  proctl invoice  -void <invoice_id> [-note <text>]
  proctl credit   -id <uuid|base32>
  proctl credit   -id <uuid|base32> -add <cents> [-note <text>]
  proctl credit   -id <uuid|base32> -vip [-per-month <cents>] [-note <text>]
  proctl credit   -zero <credit_id> [-note <text>]`)
}

// parseBrigadeID accepts the uuid or the base32 form used on nodes and realms.
func parseBrigadeID(s string) (uuid.UUID, error) {
	s = strings.TrimSpace(s)
	if id, err := uuid.Parse(s); err == nil {
		return id, nil
	}

	buf, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(strings.TrimRight(s, "=")))
	if err != nil || len(buf) != 16 {
		return uuid.Nil, fmt.Errorf("brigade id %q: neither uuid nor base32: %w", s, errUsage)
	}

	return uuid.FromBytes(buf)
}

// parseUntil accepts RFC 3339 or a date (start of that day, UTC); empty = open-ended.
func parseUntil(s string) (pgtype.Timestamp, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return pgtype.Timestamp{}, nil
	}

	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return pgtype.Timestamp{Time: t.UTC(), Valid: true}, nil
	}

	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return pgtype.Timestamp{}, fmt.Errorf("until %q: want RFC 3339 or YYYY-MM-DD: %w", s, errUsage)
	}

	return pgtype.Timestamp{Time: t.UTC(), Valid: true}, nil
}

const (
	sqlBrigadeExists = `
SELECT b.brigadier, d.brigade_id IS NOT NULL
FROM head.brigadiers b
LEFT JOIN head.deleted_brigadiers d ON d.brigade_id = b.brigade_id
WHERE b.brigade_id = $1
`
	sqlProOn = `
INSERT INTO head.brigadier_pro (brigade_id, state, trial_until, paid_until, finalizer, reason)
VALUES ($1, 'paid', NULL, $2, false, $3)
ON CONFLICT (brigade_id) DO UPDATE SET
	state = 'paid', trial_until = NULL, paid_until = EXCLUDED.paid_until, finalizer = false, reason = EXCLUDED.reason
`
	sqlProOff = `
UPDATE head.brigadier_pro
SET state = 'cancelled', finalizer = false, reason = $2
WHERE brigade_id = $1
`
	sqlEndClaims = `
UPDATE head.pro_trial_claims
SET ended_at = NOW() AT TIME ZONE 'UTC'
WHERE brigade_id = $1 AND ended_at IS NULL
`
	sqlAddAction = `
INSERT INTO head.brigadier_pro_actions (brigade_id, event_time, event_name, event_info)
VALUES ($1, NOW() AT TIME ZONE 'UTC', $2, $3)
`
	sqlAddKey = `
INSERT INTO head.brigadier_pro_keys (brigade_id, kind, link, note)
VALUES ($1, $2, $3, $4)
RETURNING key_id
`
	sqlState = `
SELECT state, trial_until, paid_until, trial_used_at, finalizer, reason, update_time
FROM head.brigadier_pro
WHERE brigade_id = $1
`
	sqlClaims = `
SELECT telegram_id, claimed_at, until, ended_at
FROM head.pro_trial_claims
WHERE brigade_id = $1
ORDER BY claimed_at
`
	sqlActions = `
SELECT event_time, event_name, event_info
FROM head.brigadier_pro_actions
WHERE brigade_id = $1
ORDER BY event_time DESC
LIMIT 20
`
)

// checkBrigade refuses unknown and deleted brigades.
func checkBrigade(ctx context.Context, db *pgxpool.Pool, id uuid.UUID) (string, error) {
	var (
		name    string
		deleted bool
	)

	if err := db.QueryRow(ctx, sqlBrigadeExists, id).Scan(&name, &deleted); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", fmt.Errorf("brigade %s: not found", id)
		}

		return "", fmt.Errorf("brigade %s: %w", id, err)
	}

	if deleted {
		return name, fmt.Errorf("brigade %s (%s) is deleted", id, name)
	}

	return name, nil
}

func cmdProOn(ctx context.Context, db *pgxpool.Pool, args []string) error {
	fs := flag.NewFlagSet("proon", flag.ContinueOnError)
	idArg := fs.String("id", "", "brigade id (uuid or base32)")
	untilArg := fs.String("until", "", "end of the paid period, RFC 3339 or YYYY-MM-DD (UTC); empty = open-ended")
	reason := fs.String("reason", "manual proon", "note for the journal")

	if err := fs.Parse(args); err != nil || *idArg == "" {
		return fmt.Errorf("proon -id <uuid|base32> [-until <time>] [-reason <text>]: %w", errUsage)
	}

	id, err := parseBrigadeID(*idArg)
	if err != nil {
		return err
	}

	until, err := parseUntil(*untilArg)
	if err != nil {
		return err
	}

	if until.Valid && !until.Time.After(time.Now().UTC()) {
		return fmt.Errorf("until %s is in the past: %w", until.Time.Format(time.RFC3339), errUsage)
	}

	name, err := checkBrigade(ctx, db, id)
	if err != nil {
		return err
	}

	tx, err := db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)

	info := "proctl proon"
	if until.Valid {
		info += " until " + until.Time.Format(time.RFC3339)
	} else {
		info += " open-ended"
	}

	// the same switch ckpro makes from the billing feed (internal/prostate)
	if _, err := prostate.SetPaid(ctx, tx, id, until, *reason, info+": "+*reason); err != nil {
		return fmt.Errorf("proon: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}

	fmt.Printf("%s (%s): PRO paid, %s; ckpro switches the node within a minute\n", name, id, strings.TrimPrefix(info, "proctl proon "))

	return nil
}

func cmdProOff(ctx context.Context, db *pgxpool.Pool, args []string) error {
	fs := flag.NewFlagSet("prooff", flag.ContinueOnError)
	idArg := fs.String("id", "", "brigade id (uuid or base32)")
	reason := fs.String("reason", "", "why (required, goes to the journal and the node)")

	if err := fs.Parse(args); err != nil || *idArg == "" || strings.TrimSpace(*reason) == "" {
		return fmt.Errorf("prooff -id <uuid|base32> -reason <text>: %w", errUsage)
	}

	id, err := parseBrigadeID(*idArg)
	if err != nil {
		return err
	}

	name, err := checkBrigade(ctx, db, id)
	if err != nil {
		return err
	}

	tx, err := db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)

	tag, err := tx.Exec(ctx, sqlProOff, id, *reason)
	if err != nil {
		return fmt.Errorf("prooff: %w", err)
	}

	if tag.RowsAffected() == 0 {
		return fmt.Errorf("brigade %s (%s) has no PRO row, nothing to cancel", id, name)
	}

	if _, err := tx.Exec(ctx, sqlEndClaims, id); err != nil {
		return fmt.Errorf("end claims: %w", err)
	}

	if _, err := tx.Exec(ctx, sqlAddAction, id, "cancel", "proctl prooff: "+*reason); err != nil {
		return fmt.Errorf("add action: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}

	fmt.Printf("%s (%s): PRO cancelled (%s); ckpro switches the node within a minute\n", name, id, *reason)

	return nil
}

func cmdProKey(ctx context.Context, db *pgxpool.Pool, args []string) error {
	fs := flag.NewFlagSet("prokey", flag.ContinueOnError)
	idArg := fs.String("id", "", "brigade id (uuid or base32)")
	link := fs.String("link", "", "socket key link to store by hand")
	kind := fs.String("kind", "basic", "basic | unlim")
	note := fs.String("note", "", "free note")
	list := fs.Bool("list", false, "list the brigade's keys")
	sync := fs.Bool("sync", false, "pull the brigade's goods from the partner")
	issue := fs.Bool("issue", false, "ask the partner for a key of -kind, then sync")
	probe := fs.Bool("probe", false, "print the partner's goods for -id or -user, decoded; no database")
	userArg := fs.String("user", "", "partner user id (obfuscated brigade id) for -probe")
	revoke := fs.Int64("revoke", 0, "key_id to revoke")
	local := fs.Bool("local", false, "with -revoke: mark the row only, do not call the partner")
	reason := fs.String("reason", "", "note for a revoke")
	request := fs.String("request", "", "with -issue: idempotency id sent to the partner (default: a new uuid)")
	tg := fs.String("tg", "", "raw Telegram id of the brigadier: optional with -issue / -included (without it the billing user is found by the brigade's user_id), optional with -probe (binding check); used for the calls only")
	includedSet := fs.Bool("included", false, "issue the included set (PRO_INCLUDED_KEYS of PRO_INCLUDED_KIND) once, by hand for a brigade switched on with proon")

	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("prokey: %w", errUsage)
	}

	if *kind != partner.KindBasic && *kind != partner.KindUnlim {
		return fmt.Errorf("kind %q: want basic or unlim: %w", *kind, errUsage)
	}

	switch {
	case *probe:
		return probeKeys(ctx, *idArg, *userArg, *tg)

	case *revoke > 0:
		var p prokeys.Partner

		if !*local {
			client, err := partnerClient()
			if err != nil && !errors.Is(err, errPartnerOff) {
				return err
			}

			if client != nil {
				p = client
			}
		}

		bid, err := prokeys.RevokeKey(ctx, db, p, *revoke, *reason, *local)
		if err != nil {
			return err
		}

		fmt.Printf("key %d of %s revoked\n", *revoke, bid)

		return nil

	case *idArg == "":
		return fmt.Errorf("prokey needs -id (or -revoke <key_id>, or -probe -user <id>): %w", errUsage)
	}

	id, err := parseBrigadeID(*idArg)
	if err != nil {
		return err
	}

	name, err := checkBrigade(ctx, db, id)
	if err != nil {
		return err
	}

	switch {
	case *sync:
		client, err := partnerClient()
		if err != nil {
			return err
		}

		rep, err := prokeys.Sync(ctx, db, client, id)
		if err != nil {
			return err
		}

		printReport(name, id, client.Config().UserID(id), rep)

		return nil

	case *includedSet:
		client, err := partnerClient()
		if err != nil {
			return err
		}

		if client.Config().IssueStyle() != partner.IssueStyleAdmin {
			return fmt.Errorf("prokey -included needs the billing admin API (PRO_ADMIN_TOKEN): %w", errUsage)
		}

		count, includedKind := includedKnobs()

		var rep *prokeys.IncludedReport

		if *tg == "" {
			rep, err = prokeys.IssueIncludedForBrigade(ctx, db, client, id, includedKind, count)
		} else {
			rep, err = prokeys.IssueIncludedFor(ctx, db, client, id, *tg, includedKind, count)
		}

		if rep != nil {
			fmt.Printf("%s (%s): included set %s: %d issued, %d already there\n", name, id, map[bool]string{true: "complete", false: "incomplete"}[rep.Complete], rep.Issued, rep.Had)
		}

		return err

	case *issue:
		client, err := partnerClient()
		if err != nil {
			return err
		}

		reqID := *request
		if reqID == "" {
			reqID = uuid.New().String()
		}

		if client.Config().IssueStyle() == partner.IssueStyleAdmin {
			var out *prokeys.Issued

			if *tg == "" {
				out, err = prokeys.IssueKeyForBrigade(ctx, db, client, id, *kind, reqID)
			} else {
				out, err = prokeys.IssueKeyFor(ctx, db, client, id, *kind, reqID, *tg)
			}

			if err != nil {
				return err
			}

			printIssued(name, id, *kind, out)

			return nil
		}

		rep, err := prokeys.IssueKey(ctx, db, client, id, *kind, reqID)
		if err != nil {
			if errors.Is(err, partner.ErrNoIssueEndpoint) {
				product, _ := client.Config().ProductFor(*kind)
				fmt.Printf("%s (%s): %s\n  by hand: billing admin -> Add goods, product %s (%s), user %s; then: proctl prokey -id %s -sync\n",
					name, id, partner.ErrNoIssueEndpoint, product, *kind, client.Config().UserID(id), id)
			}

			return err
		}

		printReport(name, id, client.Config().UserID(id), rep)

		return nil

	case *list:
		rows, err := prokeys.List(ctx, db, id)
		if err != nil {
			return err
		}

		return printRows(name, id, rows)
	}

	if strings.TrimSpace(*link) == "" {
		return fmt.Errorf("prokey -id <id> (-sync | -issue | -list | -link <url>): %w", errUsage)
	}

	var keyID int64
	if err := db.QueryRow(ctx, sqlAddKey, id, *kind, strings.TrimSpace(*link), *note).Scan(&keyID); err != nil {
		return fmt.Errorf("add key: %w", err)
	}

	if _, err := db.Exec(ctx, sqlAddAction, id, "key", fmt.Sprintf("proctl prokey add %d (%s) by hand", keyID, *kind)); err != nil {
		return fmt.Errorf("add action: %w", err)
	}

	fmt.Printf("%s (%s): key %d (%s) stored\n", name, id, keyID, *kind)

	return nil
}

var errPartnerOff = errors.New("partner is off: set PRO_PRODUCT_BASIC / PRO_PRODUCT_UNLIM, OBFS_UUID and VIP_ENDPOINT (ckpro.env)")

// partnerClient builds the partner client from the environment; errPartnerOff
// when no PRO product id is configured.
func partnerClient() (*partner.Client, error) {
	cfg, err := partner.ConfigFromEnv()
	if err != nil {
		return nil, err
	}

	if !cfg.Enabled() {
		return nil, errPartnerOff
	}

	return partner.New(cfg, nil)
}

// printIssued reports a key created through the billing admin API.
func printIssued(name string, id uuid.UUID, kind string, out *prokeys.Issued) {
	fmt.Printf("%s (%s): %s key created via the billing admin on user db %d\n", name, id, kind, out.UserDB)

	switch {
	case out.Key != nil:
		fmt.Printf("  key %s (content version %d, domain %s)\n", out.Key.Name, out.Key.Version, out.Key.Domain)
	default:
		fmt.Printf("  content not decoded: %s\n", out.DecodeErr)
	}

	switch {
	case out.SyncErr != "":
		fmt.Printf("  not stored yet: the sync after the creation failed (%s); the next ckpro sync stores it\n", out.SyncErr)
	case out.Stored:
		fmt.Printf("  stored: the goods list already carries it (%d rows now)\n", len(out.Report.Rows))
	default:
		fmt.Printf("  not in the goods list yet; the next ckpro sync (or proctl prokey -sync) stores it\n")
	}
}

// includedKnobs reads PRO_INCLUDED_KEYS (default 3) and PRO_INCLUDED_KIND (default unlim), as ckpro and prokey do.
func includedKnobs() (int, string) {
	count := 3

	if v := strings.TrimSpace(os.Getenv("PRO_INCLUDED_KEYS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			count = n
		}
	}

	kind := strings.ToLower(strings.TrimSpace(os.Getenv("PRO_INCLUDED_KIND")))
	if kind != partner.KindBasic {
		kind = partner.KindUnlim
	}

	return count, kind
}

// probeKeys prints the partner's goods of one user with the decoded links and,
// with -tg, whether that Telegram id's billing user is this very user.
func probeKeys(ctx context.Context, idArg, userArg, tgArg string) error {
	client, err := partnerClient()
	if err != nil {
		return err
	}

	cfg := client.Config()

	var userID uuid.UUID

	switch {
	case userArg != "":
		userID, err = uuid.Parse(strings.TrimSpace(userArg))
		if err != nil {
			return fmt.Errorf("user id %q: %w", userArg, errUsage)
		}
	case idArg != "":
		id, err := parseBrigadeID(idArg)
		if err != nil {
			return err
		}

		userID = cfg.UserID(id)
	default:
		return fmt.Errorf("probe needs -id or -user: %w", errUsage)
	}

	if tgArg != "" {
		u, err := client.LookupUser(ctx, tgArg)

		switch {
		case errors.Is(err, partner.ErrNoBillingUser):
			fmt.Println("billing user for the Telegram id: none (reserve the brigade first)")
		case err != nil:
			return err
		case u.UserID == userID:
			fmt.Printf("billing user for the Telegram id: %s (db %d, since %s) = this user, binding ok\n", u.UserID, u.DBID, u.Created)
		default:
			fmt.Printf("billing user for the Telegram id: %s (db %d, since %s) is NOT %s: a key created by Telegram id would land there\n",
				u.UserID, u.DBID, u.Created, userID)
		}
	}

	goods, raw, err := client.Goods(ctx, userID)
	if err != nil {
		if len(raw) > 0 {
			fmt.Fprintf(os.Stderr, "%s: partner answer: %.500s\n", LogTag, raw)
		}

		return err
	}

	fmt.Printf("partner user %s = brigade %s: %d goods from %s\n", userID, cfg.UserID(userID), len(goods), cfg.KeyListURL)

	for i, g := range goods {
		kind, ok := cfg.KindOf(g.ProductID)
		if !ok {
			kind = "other"
		}

		fmt.Printf("%d. %-5s good %s product %s %s %s %s until %s\n", i+1, kind, g.GoodID, g.ProductID, g.Provider, g.Price, g.Currency,
			g.Expiry.UTC().Format(time.RFC3339))

		k, err := socketkey.Decode(g.Content)
		if err != nil {
			fmt.Printf("   content: %s\n   (not decoded: %s)\n", g.Content, err)

			continue
		}

		fmt.Printf("   name %s (content version %d, domain %s)\n", k.Name, k.Version, k.Domain)

		if k.VLESS != "" {
			fmt.Printf("   vless: %s\n", k.VLESS)
		}

		if k.SS != "" {
			fmt.Printf("   ss:    %s\n", k.SS)
		}

		if k.Subscription != "" {
			fmt.Printf("   sub:   %s\n", k.Subscription)
		}
	}

	return nil
}

func printReport(name string, id, userID uuid.UUID, rep *prokeys.Report) {
	fmt.Printf("%s (%s, partner user %s): +%d new, %d updated, %d gone", name, id, userID, rep.Added, rep.Updated, rep.Gone)

	if len(rep.Ignored) > 0 {
		fmt.Printf(", %d other goods ignored (", len(rep.Ignored))

		for i, g := range rep.Ignored {
			if i > 0 {
				fmt.Print(", ")
			}

			fmt.Printf("%.8s %s", g.ProductID, g.Provider)
		}

		fmt.Print(")")
	}

	if len(rep.Undecodable) > 0 {
		fmt.Printf(", %d not decoded: %s", len(rep.Undecodable), strings.Join(rep.Undecodable, " "))
	}

	fmt.Println()

	_ = printRows("", id, rep.Rows)
}

func printRows(name string, id uuid.UUID, rows []prokeys.Row) error {
	if name != "" {
		fmt.Printf("%s (%s) keys:\n", name, id)
	}

	if len(rows) == 0 {
		fmt.Println("  (none)")

		return nil
	}

	for _, r := range rows {
		status := "active"
		if r.RevokedAt.Valid {
			status = "revoked " + r.RevokedAt.Time.Format("2006-01-02")
		}

		good := r.GoodID
		if good == "" {
			good = "(by hand)"
		}

		host := r.Host()

		fmt.Printf("  %d  %-5s  %s  %s  until %s  %s  %s  %s\n", r.KeyID, r.Kind, r.IssuedAt.Format("2006-01-02"), status,
			fmtTS(r.ExpiresAt), good, host, r.Note)
	}

	return nil
}
func cmdProState(ctx context.Context, db *pgxpool.Pool, args []string) error {
	fs := flag.NewFlagSet("prostate", flag.ContinueOnError)
	idArg := fs.String("id", "", "brigade id (uuid or base32)")

	if err := fs.Parse(args); err != nil || *idArg == "" {
		return fmt.Errorf("prostate -id <uuid|base32>: %w", errUsage)
	}

	id, err := parseBrigadeID(*idArg)
	if err != nil {
		return err
	}

	name, err := checkBrigade(ctx, db, id)
	if err != nil {
		fmt.Printf("%s\n", err)
	}

	bid := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(id[:])
	fmt.Printf("brigade %s = %s  %s\n", id, bid, name)

	var (
		state, reason                                  string
		trialUntil, paidUntil, trialUsedAt, updateTime pgtype.Timestamp
		finalizer                                      bool
	)

	err = db.QueryRow(ctx, sqlState, id).Scan(&state, &trialUntil, &paidUntil, &trialUsedAt, &finalizer, &reason, &updateTime)

	switch {
	case errors.Is(err, pgx.ErrNoRows):
		fmt.Println("PRO: no row (never PRO)")
	case err != nil:
		return fmt.Errorf("state: %w", err)
	default:
		fmt.Printf("PRO: state=%s trial_until=%s paid_until=%s free_period_used=%s node_applied=%v reason=%q updated=%s\n",
			state, fmtTS(trialUntil), fmtTS(paidUntil), fmtTS(trialUsedAt), finalizer, reason, fmtTS(updateTime))
	}

	rows, err := db.Query(ctx, sqlClaims, id)
	if err != nil {
		return fmt.Errorf("claims: %w", err)
	}

	for rows.Next() {
		var (
			tgid                      int64
			claimedAt, until, endedAt pgtype.Timestamp
		)

		if err := rows.Scan(&tgid, &claimedAt, &until, &endedAt); err != nil {
			rows.Close()

			return fmt.Errorf("scan claim: %w", err)
		}

		fmt.Printf("claim: tgid(covered)=%d claimed=%s until=%s ended=%s\n", tgid, fmtTS(claimedAt), fmtTS(until), fmtTS(endedAt))
	}

	rows.Close()

	rows, err = db.Query(ctx, sqlActions, id)
	if err != nil {
		return fmt.Errorf("actions: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			at         pgtype.Timestamp
			name, info string
		)

		if err := rows.Scan(&at, &name, &info); err != nil {
			return fmt.Errorf("scan action: %w", err)
		}

		fmt.Printf("action: %s %-6s %s\n", fmtTS(at), name, info)
	}

	if pcfg, err := partner.ConfigFromEnv(); err == nil {
		if err := printBillingUser(ctx, db, pcfg, id); err != nil {
			fmt.Printf("billing user: %s\n", err)
		}
	}

	card, ok, err := procards.ForBrigade(ctx, db, id)
	switch {
	case err != nil:
		return err
	case ok:
		fmt.Printf("card: %d batch %q given %s to chat %d\n", card.CardID, card.Batch, fmtTS(card.GivenAt), card.TelegramID.Int64)
	default:
		fmt.Println("card: none")
	}

	keys, err := prokeys.List(ctx, db, id)
	if err != nil {
		return err
	}

	return printRows("keys", id, keys)
}

func fmtTS(ts pgtype.Timestamp) string {
	if !ts.Valid {
		return "-"
	}

	return ts.Time.UTC().Format(time.RFC3339)
}
