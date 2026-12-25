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

// cmdInvoice - the PRO ledger by hand (internal/proledger, patch 029):
//
//	proctl invoice -id <uuid|base32>                 invoices with their lines, and the payments
//	proctl invoice -paid <invoice_id> [-amount <cents>] [-ref <text>] [-note <text>]
//	proctl invoice -void <invoice_id> [-note <text>]
func cmdInvoice(ctx context.Context, db *pgxpool.Pool, args []string) error {
	fs := flag.NewFlagSet("invoice", flag.ContinueOnError)
	idArg := fs.String("id", "", "brigade id (uuid or base32): list its invoices and payments")
	paid := fs.Int64("paid", 0, "invoice id to settle by hand")
	void := fs.Int64("void", 0, "invoice id to cancel")
	amount := fs.Int64("amount", -1, "with -paid: the amount received, cents")
	ref := fs.String("ref", "", "with -paid: payment reference")
	note := fs.String("note", "", "with -paid / -void: a note")

	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("invoice: %w", errUsage)
	}

	switch {
	case *idArg != "" && *paid == 0 && *void == 0:
		id, err := parseBrigadeID(*idArg)
		if err != nil {
			return err
		}

		return listInvoices(ctx, db, id)

	case *paid != 0 && *idArg == "" && *void == 0:
		var cents *int64
		if *amount >= 0 {
			cents = amount
		}

		if err := proledger.MarkPaidOne(ctx, db, *paid, cents, time.Now().UTC(), proledger.SourceManual, strings.TrimSpace(*ref), strings.TrimSpace(*note)); err != nil {
			return err
		}

		fmt.Printf("invoice %d: paid\n", *paid)

		return nil

	case *void != 0 && *idArg == "" && *paid == 0:
		if err := proledger.Void(ctx, db, *void, strings.TrimSpace(*note)); err != nil {
			return err
		}

		fmt.Printf("invoice %d: void\n", *void)

		return nil

	default:
		return fmt.Errorf("invoice: one of -id, -paid, -void: %w", errUsage)
	}
}

func listInvoices(ctx context.Context, db *pgxpool.Pool, id interface{ String() string }) error {
	bid, err := parseBrigadeID(id.String())
	if err != nil {
		return err
	}

	invoices, err := proledger.List(ctx, db, bid)
	if err != nil {
		return err
	}

	fmt.Printf("brigade %s: %d invoice(s)\n", bid, len(invoices))

	for _, inv := range invoices {
		paid := "-"
		if inv.PaidAt.Valid {
			paid = inv.PaidAt.Time.Format("2006-01-02 15:04")
		}

		fmt.Printf("#%d %-6s %-5s %s -> %s  subscription %s  keys %s  total %s  credit %s  due %s  paid %s  ref %q  %s\n",
			inv.InvoiceID, inv.Kind, inv.Status, inv.PeriodStart.Format("2006-01-02"), inv.PeriodEnd.Format("2006-01-02"),
			proledger.Amount(inv.SubscriptionCents), proledger.Amount(inv.KeysCents), proledger.Amount(inv.TotalCents),
			proledger.Amount(inv.CreditCents), proledger.Amount(inv.TotalCents-inv.CreditCents), paid, inv.PaymentRef, inv.Note)

		lines, err := proledger.Lines(ctx, db, inv.InvoiceID)
		if err != nil {
			return err
		}

		for _, l := range lines {
			switch l.Kind {
			case proledger.LineSubscription, proledger.LineCredit:
				fmt.Printf("    %-12s %-11s %s\n", l.Kind, l.Variant, proledger.Amount(l.Cents))
			default:
				ended := ""
				if !l.EndedAt.IsZero() {
					ended = " ended " + l.EndedAt.Format("2006-01-02")
				}

				fmt.Printf("    %-12s %-11s key %d %s  %d of %d days%s  %s\n", l.Kind, l.Variant, l.KeyID, l.GoodID, l.Days, l.PeriodDays, ended, proledger.Amount(l.Cents))
			}
		}
	}

	payments, err := proledger.Payments(ctx, db, bid)
	if err != nil {
		return err
	}

	fmt.Printf("%d payment(s)\n", len(payments))

	for _, p := range payments {
		amount := "amount unknown"
		if p.AmountCents.Valid {
			amount = proledger.Amount(p.AmountCents.Int64)
		}

		fmt.Printf("  %s %-8s invoice #%d %s ref %q %s\n", p.PaidAt.Format("2006-01-02 15:04"), p.Source, p.InvoiceID, amount, p.Ref, p.Note)
	}

	return nil
}
