package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/vpngen/ministry/internal/procards"
)

// cmdCard - the Generator Card pools (internal/procards, CARDS.md):
//
//	proctl card -import <csv> [-pool <name>] [-batch <label>]   load the provider's export (columns id,url,...); pool pro = the PRO hand-out
//	proctl card -stats                                          free / given / disabled per pool
//	proctl card -list [-pool <name>] [-status free|given|disabled] [-limit n] [-full]
//	proctl card -give -id <uuid|base32>                         hand a PRO-pool card to the brigade now (its chat gets the push)
//	proctl card -gift -pool <name> (-tg <telegram id> | -ids <file>) [-n]
//	                                                            hand a card of a campaign pool to each Telegram id (raw ids, one per
//	                                                            line; needs TELEGRAM_ID_COVER in the env); -n checks and writes nothing
//	proctl card -disable <card_id> [-note <text>]               take a free card out of its pool
func cmdCard(ctx context.Context, db *pgxpool.Pool, args []string) error {
	fs := flag.NewFlagSet("card", flag.ContinueOnError)
	importFile := fs.String("import", "", "CSV from the card provider")
	pool := fs.String("pool", "", "pool: with -import default pro (the PRO hand-out), with -list default every pool, required with -gift")
	batch := fs.String("batch", "", "label of the import (default: the file name)")
	stats := fs.Bool("stats", false, "count the pools")
	list := fs.Bool("list", false, "list cards")
	status := fs.String("status", "", "with -list: free | given | disabled")
	limit := fs.Int("limit", 50, "with -list: rows")
	full := fs.Bool("full", false, "with -list: print whole links")
	give := fs.Bool("give", false, "hand a PRO-pool card to the brigade -id")
	idArg := fs.String("id", "", "brigade id (uuid or base32) for -give")
	gift := fs.Bool("gift", false, "hand a card of -pool to the chats -tg / -ids")
	tgArg := fs.String("tg", "", "with -gift: one raw Telegram id")
	idsFile := fs.String("ids", "", "with -gift: file with raw Telegram ids, one per line (# comments)")
	dry := fs.Bool("n", false, "with -gift: check every id and write nothing")
	disable := fs.Int64("disable", 0, "card_id to take out of the pool")
	note := fs.String("note", "", "with -disable: why")

	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("card: %w", errUsage)
	}

	switch {
	case *importFile != "":
		if *pool == "" {
			*pool = procards.PoolPro
		}

		return cardImport(ctx, db, *importFile, *pool, *batch)
	case *stats:
		return cardStats(ctx, db)
	case *list:
		return cardList(ctx, db, *status, *pool, *limit, *full)
	case *give:
		if *idArg == "" {
			return fmt.Errorf("card -give -id <uuid|base32>: %w", errUsage)
		}

		return cardGive(ctx, db, *idArg)
	case *gift:
		if *pool == "" || (*tgArg == "" && *idsFile == "") || (*tgArg != "" && *idsFile != "") {
			return fmt.Errorf("card -gift -pool <name> (-tg <telegram id> | -ids <file>) [-n]: %w", errUsage)
		}

		return cardGift(ctx, db, *pool, *tgArg, *idsFile, *dry)
	case *disable != 0:
		if err := procards.Disable(ctx, db, *disable, *note); err != nil {
			return err
		}

		fmt.Printf("card %d disabled\n", *disable)

		return nil
	default:
		return fmt.Errorf("card: one of -import, -stats, -list, -give, -gift, -disable: %w", errUsage)
	}
}

func cardImport(ctx context.Context, db *pgxpool.Pool, file, pool, batch string) error {
	f, err := os.Open(file)
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	defer f.Close()

	rows, err := procards.ParseCSV(f)
	if err != nil {
		return err
	}

	if batch == "" {
		batch = strings.TrimSuffix(filepath.Base(file), filepath.Ext(file))
	}

	st, err := procards.Import(ctx, db, rows, pool, batch)
	if err != nil {
		return err
	}

	fmt.Printf("pool %q batch %q: %d links in the file, %d added, %d already known\n", pool, batch, st.Read, st.Inserted, st.Duplicates)

	return cardStats(ctx, db)
}

func cardStats(ctx context.Context, db *pgxpool.Pool) error {
	pools, err := procards.Pools(ctx, db)
	if err != nil {
		return err
	}

	if len(pools) == 0 {
		fmt.Println("cards: no pools, nothing imported")

		return nil
	}

	for _, p := range pools {
		fmt.Printf("pool %-24s %4d free, %4d given, %4d disabled\n", p.Pool+":", p.Free, p.Given, p.Disabled)
	}

	return nil
}

func cardList(ctx context.Context, db *pgxpool.Pool, status, pool string, limit int, full bool) error {
	switch status {
	case "", "free", "given", "disabled":
	default:
		return fmt.Errorf("card -list -status free|given|disabled: %w", errUsage)
	}

	cards, err := procards.List(ctx, db, status, pool, limit)
	if err != nil {
		return err
	}

	for _, c := range cards {
		printCard(c, full)
	}

	fmt.Printf("%d cards\n", len(cards))

	return nil
}

func cardGive(ctx context.Context, db *pgxpool.Pool, idArg string) error {
	id, err := parseBrigadeID(idArg)
	if err != nil {
		return err
	}

	name, err := checkBrigade(ctx, db, id)
	if err != nil {
		return err
	}

	c, err := procards.GiveToBrigade(ctx, db, id, time.Now().UTC(), "proctl card -give")

	switch {
	case err == nil:
		fmt.Printf("%s (%s): card %d given, the bot sends it to the chat within a few minutes\n", name, id, c.CardID)
	case errors.Is(err, procards.ErrHasCard):
		fmt.Printf("%s (%s): already has card %d, given %s\n", name, id, c.CardID, fmtTS(c.GivenAt))
	case errors.Is(err, procards.ErrChatHasCard):
		fmt.Printf("%s (%s): its chat already got card %d (journaled, nothing sent)\n", name, id, c.CardID)
	default:
		return err
	}

	return nil
}

// cardGift hands a card of the campaign pool to every Telegram id of the list
// (-tg or -ids). The ids are the raw Telegram ids as a person sees them; the
// ministry keeps them XOR TELEGRAM_ID_COVER (the bot's secret), so the cover
// must be in the environment. Every id gets one line: given (card and brigade),
// already had a card, unknown to the ministry (never started the bot, or
// registered before the chat ids were kept), or a bad line. With dry nothing is
// written. Stops at an empty pool.
func cardGift(ctx context.Context, db *pgxpool.Pool, pool, tgArg, idsFile string, dry bool) error {
	cover, err := telegramIDCover()
	if err != nil {
		return err
	}

	lines := []string{tgArg}
	if idsFile != "" {
		if lines, err = readLines(idsFile); err != nil {
			return err
		}
	}

	var (
		now  = time.Now().UTC()
		info = "proctl card -gift pool " + pool
		seen = make(map[int64]bool, len(lines))
		n    struct{ given, had, unknown, bad, dup int }
	)

	if dry {
		info += " (dry run)"
	}

	for _, line := range lines {
		raw, err := strconv.ParseInt(line, 10, 64)
		if err != nil || raw <= 0 {
			n.bad++
			fmt.Printf("%-14s skipped: not a Telegram id (a username cannot be messaged, the bot needs the numeric id)\n", line)

			continue
		}

		if seen[raw] {
			n.dup++
			fmt.Printf("%-14d repeated in the list\n", raw)

			continue
		}
		seen[raw] = true

		res, err := procards.Gift(ctx, db, pool, raw^cover, now, info, dry)

		switch {
		case err == nil:
			n.given++
			verb := "given"
			if dry {
				verb = "would get"
			}

			deleted := ""
			if res.Deleted {
				deleted = " (deleted brigade, the chat still gets the push)"
			}

			fmt.Printf("%-14d %s card %d via brigade %s (%s)%s\n", raw, verb, res.Card.CardID, res.Brigadier, res.BrigadeID, deleted)
		case errors.Is(err, procards.ErrChatHasCard), errors.Is(err, procards.ErrHasCard):
			n.had++
			fmt.Printf("%-14d already has card %d (given %s), nothing sent\n", raw, res.Card.CardID, fmtTS(res.Card.GivenAt))
		case errors.Is(err, procards.ErrNoBrigade):
			n.unknown++
			fmt.Printf("%-14d unknown to the ministry: never started the bot, or registered before the chat ids were kept\n", raw)
		case errors.Is(err, procards.ErrPoolEmpty):
			fmt.Printf("%-14d pool %q is empty, stopping here: import more links and run the same list again\n", raw, pool)

			return cardGiftSummary(ctx, db, dry, n.given, n.had, n.unknown, n.bad, n.dup)
		default:
			return fmt.Errorf("%d: %w", raw, err)
		}
	}

	return cardGiftSummary(ctx, db, dry, n.given, n.had, n.unknown, n.bad, n.dup)
}

func cardGiftSummary(ctx context.Context, db *pgxpool.Pool, dry bool, given, had, unknown, bad, dup int) error {
	verb := "given"
	if dry {
		verb = "would be given"
	}

	fmt.Printf("%d %s, %d already had a card, %d unknown to the ministry, %d bad lines, %d repeats\n", given, verb, had, unknown, bad, dup)

	if dry {
		fmt.Println("dry run: nothing written")
	} else if given > 0 {
		fmt.Println("the bot sends the pushes within a few minutes (readpush, one per cycle)")
	}

	return cardStats(ctx, db)
}

// telegramIDCover: the bot's TELEGRAM_ID_COVER, the XOR mask every chat id
// carries in the ministry's tables.
func telegramIDCover() (int64, error) {
	raw := strings.TrimSpace(os.Getenv("TELEGRAM_ID_COVER"))
	if raw == "" {
		return 0, fmt.Errorf("TELEGRAM_ID_COVER is not set: the ministry keeps Telegram ids XOR this bot secret; run as TELEGRAM_ID_COVER=<value from the bot's env> proctl card -gift ...: %w", errUsage)
	}

	cover, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || cover == 0 {
		return 0, fmt.Errorf("TELEGRAM_ID_COVER %q: want a non-zero integer: %w", raw, errUsage)
	}

	return cover, nil
}

// readLines: non-empty lines of the file without # comments, trimmed; a
// leading @ or a trailing comment is stripped so a pasted "@name" or
// "123 # Ivan" still reads.
func readLines(file string) ([]string, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, fmt.Errorf("open: %w", err)
	}
	defer f.Close()

	var lines []string

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}

		line = strings.TrimSpace(strings.TrimPrefix(line, "\xef\xbb\xbf"))
		if line == "" {
			continue
		}

		lines = append(lines, line)
	}

	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", file, err)
	}

	if len(lines) == 0 {
		return nil, fmt.Errorf("%s: no ids: %w", file, errUsage)
	}

	return lines, nil
}

// printCard: id, status, pool, batch, when and to whom, the link (masked unless full).
func printCard(c procards.Card, full bool) {
	who := "-"
	if c.BrigadeID.Valid {
		who = fmt.Sprintf("%s chat %d at %s", uuidString(c.BrigadeID.Bytes), c.TelegramID.Int64, fmtTS(c.GivenAt))
	}

	link := c.Link
	if !full && len(link) > 24 {
		link = link[:16] + "…" + link[len(link)-6:]
	}

	fmt.Printf("  %-5d %-8s %-12s %-24s %s  %s  %s\n", c.CardID, c.Status(), c.Pool, c.Batch, who, link, c.Note)
}

func uuidString(b [16]byte) string {
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
