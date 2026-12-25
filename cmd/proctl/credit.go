package main

import (
	"context"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/vpngen/ministry/internal/proledger"
)

// cmdCredit - the «VIP bank» by hand (internal/proledger credit.go, patch 032):
//
//	proctl credit -id <uuid|base32>                                   balance, credits and what they paid
//	proctl credit -id <uuid|base32> -add <cents> [-note <text>]       a hand grant
//	proctl credit -id <uuid|base32> -vip [-per-month <cents>] [-note]  the VIP bank from brigadier_vip.vip_expire,
//	                                                                   as protrial grants it (for a VIP brigade switched by hand)
//	proctl credit -zero <credit_id> [-note <text>]                    write a balance off
func cmdCredit(ctx context.Context, db *pgxpool.Pool, args []string) error {
	fs := flag.NewFlagSet("credit", flag.ContinueOnError)
	idArg := fs.String("id", "", "brigade id (uuid or base32)")
	add := fs.Int64("add", 0, "grant this many cents by hand")
	vip := fs.Bool("vip", false, "grant the VIP bank from the brigade's VIP expiry")
	perMonth := fs.Int64("per-month", 1000, "with -vip: cents per 30 prepaid VIP days")
	zero := fs.Int64("zero", 0, "credit id whose balance to write off")
	note := fs.String("note", "", "a note")

	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("credit: %w", errUsage)
	}

	now := time.Now().UTC()

	switch {
	case *zero != 0 && *idArg == "" && *add == 0 && !*vip:
		if err := proledger.ZeroCredit(ctx, db, *zero, strings.TrimSpace(*note)); err != nil {
			return err
		}

		fmt.Printf("credit %d: balance written off\n", *zero)

		return nil

	case *idArg != "" && *zero == 0:
		bid, err := parseBrigadeID(*idArg)
		if err != nil {
			return err
		}

		switch {
		case *add != 0 && !*vip:
			if *add < 0 {
				return fmt.Errorf("credit -add: a positive amount of cents: %w", errUsage)
			}

			id, err := proledger.Grant(ctx, db, bid, proledger.CreditSourceManual, *add, now, strings.TrimSpace(*note))
			if err != nil {
				return err
			}

			fmt.Printf("credit %d: %s granted to brigade %s\n", id, proledger.Amount(*add), bid)

		case *vip && *add == 0:
			vipUntil, err := proledger.VIPPrepaidUntil(ctx, db, bid)
			if err != nil {
				return err
			}

			cents := proledger.VIPCreditCents(now, vipUntil, *perMonth)
			if cents <= 0 {
				return fmt.Errorf("brigade %s: no prepaid VIP left (vip until %s)", bid, vipUntil.Format(time.RFC3339))
			}

			n := fmt.Sprintf("vip prepaid to %s: %d day(s) at %d cents per 30 days", vipUntil.Format("2006-01-02"), proledger.VIPCreditDays(now, vipUntil), *perMonth)
			if t := strings.TrimSpace(*note); t != "" {
				n += " | " + t
			}

			id, err := proledger.Grant(ctx, db, bid, proledger.CreditSourceVIP, cents, now, n)
			if err != nil {
				return err
			}

			fmt.Printf("credit %d: %s granted to brigade %s (%s)\n", id, proledger.Amount(cents), bid, n)

		case *add != 0 && *vip:
			return fmt.Errorf("credit: -add or -vip, not both: %w", errUsage)
		}

		return listCredits(ctx, db, bid)

	default:
		return fmt.Errorf("credit: -id <brigade> [-add <cents> | -vip] or -zero <credit_id>: %w", errUsage)
	}
}

func listCredits(ctx context.Context, db *pgxpool.Pool, bid interface{ String() string }) error {
	id, err := parseBrigadeID(bid.String())
	if err != nil {
		return err
	}

	credits, err := proledger.Credits(ctx, db, id)
	if err != nil {
		return err
	}

	fmt.Printf("brigade %s: %d credit(s), balance %s\n", id, len(credits), proledger.Amount(proledger.Balance(credits)))

	for _, c := range credits {
		fmt.Printf("  #%d %-7s %s  granted %s  left %s of %s  %s\n", c.CreditID, c.Source, c.GrantedAt.Format("2006-01-02 15:04"),
			c.GrantedAt.Format("2006-01-02"), proledger.Amount(c.LeftCents), proledger.Amount(c.TotalCents), c.Note)
	}

	uses, err := proledger.CreditUses(ctx, db, id)
	if err != nil {
		return err
	}

	fmt.Printf("%d use(s)\n", len(uses))

	for _, u := range uses {
		fmt.Printf("  %s credit #%d -> invoice #%d %s %s\n", u.UsedAt.Format("2006-01-02 15:04"), u.CreditID, u.InvoiceID, proledger.Amount(u.Cents), u.Note)
	}

	return nil
}
