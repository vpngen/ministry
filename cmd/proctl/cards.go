package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/vpngen/ministry/internal/procards"
)

// cmdCard - the Generator Card pool (internal/procards, CARDS.md):
//
//	proctl card -import <csv> [-batch <label>]   load the provider's export (columns id,url,...)
//	proctl card -stats                           free / given / disabled
//	proctl card -list [-status free|given|disabled] [-limit n] [-full]
//	proctl card -give -id <uuid|base32>          hand a card to the brigade now (its chat gets the push)
//	proctl card -disable <card_id> [-note <text>] take a free card out of the pool
func cmdCard(ctx context.Context, db *pgxpool.Pool, args []string) error {
	fs := flag.NewFlagSet("card", flag.ContinueOnError)
	importFile := fs.String("import", "", "CSV from the card provider")
	batch := fs.String("batch", "", "label of the import (default: the file name)")
	stats := fs.Bool("stats", false, "count the pool")
	list := fs.Bool("list", false, "list cards")
	status := fs.String("status", "", "with -list: free | given | disabled")
	limit := fs.Int("limit", 50, "with -list: rows")
	full := fs.Bool("full", false, "with -list: print whole links")
	give := fs.Bool("give", false, "hand a card to the brigade -id")
	idArg := fs.String("id", "", "brigade id (uuid or base32) for -give")
	disable := fs.Int64("disable", 0, "card_id to take out of the pool")
	note := fs.String("note", "", "with -disable: why")

	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("card: %w", errUsage)
	}

	switch {
	case *importFile != "":
		return cardImport(ctx, db, *importFile, *batch)
	case *stats:
		return cardStats(ctx, db)
	case *list:
		return cardList(ctx, db, *status, *limit, *full)
	case *give:
		if *idArg == "" {
			return fmt.Errorf("card -give -id <uuid|base32>: %w", errUsage)
		}

		return cardGive(ctx, db, *idArg)
	case *disable != 0:
		if err := procards.Disable(ctx, db, *disable, *note); err != nil {
			return err
		}

		fmt.Printf("card %d disabled\n", *disable)

		return nil
	default:
		return fmt.Errorf("card: one of -import, -stats, -list, -give, -disable: %w", errUsage)
	}
}

func cardImport(ctx context.Context, db *pgxpool.Pool, file, batch string) error {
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

	st, err := procards.Import(ctx, db, rows, batch)
	if err != nil {
		return err
	}

	fmt.Printf("batch %q: %d links in the file, %d added, %d already known\n", batch, st.Read, st.Inserted, st.Duplicates)

	return cardStats(ctx, db)
}

func cardStats(ctx context.Context, db *pgxpool.Pool) error {
	st, err := procards.Count(ctx, db)
	if err != nil {
		return err
	}

	fmt.Printf("cards: %d free, %d given, %d disabled\n", st.Free, st.Given, st.Disabled)

	return nil
}

func cardList(ctx context.Context, db *pgxpool.Pool, status string, limit int, full bool) error {
	switch status {
	case "", "free", "given", "disabled":
	default:
		return fmt.Errorf("card -list -status free|given|disabled: %w", errUsage)
	}

	cards, err := procards.List(ctx, db, status, limit)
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

// printCard: id, status, batch, when and to whom, the link (masked unless full).
func printCard(c procards.Card, full bool) {
	who := "-"
	if c.BrigadeID.Valid {
		who = fmt.Sprintf("%s chat %d at %s", uuidString(c.BrigadeID.Bytes), c.TelegramID.Int64, fmtTS(c.GivenAt))
	}

	link := c.Link
	if !full && len(link) > 24 {
		link = link[:16] + "…" + link[len(link)-6:]
	}

	fmt.Printf("  %-5d %-8s %-24s %s  %s  %s\n", c.CardID, c.Status(), c.Batch, who, link, c.Note)
}

func uuidString(b [16]byte) string {
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
