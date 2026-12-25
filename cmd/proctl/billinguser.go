package main

import (
	"context"
	"errors"
	"flag"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vpngen/ministry/internal/billinguser"
	"github.com/vpngen/ministry/internal/partner"
)

// cmdProUser - the brigade's billing user at the partner (internal/billinguser):
//
//	proctl prouser -id <uuid|base32>                 show: own id or bound, and what the partner says about it
//	proctl prouser -id <uuid|base32> -tg <telegram>  resolve from the Telegram id's holder and bind if it is another user
//	proctl prouser -id <uuid|base32> -bind <uuid>    bind by hand (the own id unbinds)
//	proctl prouser -id <uuid|base32> -unbind         back to the own id
func cmdProUser(ctx context.Context, db *pgxpool.Pool, args []string) error {
	fs := flag.NewFlagSet("prouser", flag.ContinueOnError)
	idArg := fs.String("id", "", "brigade id (uuid or base32)")
	tg := fs.String("tg", "", "raw Telegram id of the brigadier: ask the partner who holds it and bind the brigade there")
	bindArg := fs.String("bind", "", "billing user id to bind by hand")
	unbind := fs.Bool("unbind", false, "drop the binding")

	if err := fs.Parse(args); err != nil || *idArg == "" {
		return fmt.Errorf("prouser -id <uuid|base32> [-tg <telegram id> | -bind <user id> | -unbind]: %w", errUsage)
	}

	id, err := parseBrigadeID(*idArg)
	if err != nil {
		return err
	}

	name, err := checkBrigade(ctx, db, id)
	if err != nil {
		return err
	}

	pcfg, err := partner.ConfigFromEnv()
	if err != nil {
		return err
	}

	// without the partner knobs (ckpro.env) the obfuscation key is zero and
	// every id would print and bind as the raw brigade id: refuse
	if pcfg.ObfsUUID == uuid.Nil {
		return fmt.Errorf("OBFS_UUID is not set: run with the knobs of /etc/vgdept/ckpro.env (set -a; . /etc/vgdept/ckpro.env; set +a): %w", errUsage)
	}

	switch {
	case *unbind:
		if err := billinguser.Unbind(ctx, db, id); err != nil {
			return err
		}

		fmt.Printf("%s (%s): binding dropped, billing user is the own id %s again\n", name, id, pcfg.UserID(id))
	case *bindArg != "":
		user, err := uuid.Parse(*bindArg)
		if err != nil {
			return fmt.Errorf("bind %q: %w", *bindArg, errUsage)
		}

		wrote, err := billinguser.Bind(ctx, db, pcfg, id, user, billinguser.SourceHand)
		if err != nil {
			return err
		}

		if wrote {
			fmt.Printf("%s (%s): bound to billing user %s\n", name, id, user)
		} else {
			fmt.Printf("%s (%s): %s is the own id, binding dropped\n", name, id, user)
		}
	case *tg != "":
		client, err := partnerClient()
		if err != nil {
			return err
		}

		r, err := billinguser.Resolve(ctx, db, pcfg, client, id, *tg, billinguser.SourceHand)
		if err != nil {
			return err
		}

		switch {
		case r.Learned:
			fmt.Printf("%s (%s): the Telegram id is on billing user %s, brigade bound to it\n", name, id, r.User)
		case r.Bound:
			fmt.Printf("%s (%s): already bound to billing user %s\n", name, id, r.User)
		case r.Exists:
			fmt.Printf("%s (%s): the Telegram id is on the brigade's own billing user %s, nothing to bind\n", name, id, r.User)
		default:
			fmt.Printf("%s (%s): the partner has no user for this Telegram id; the own id %s is free to reserve\n", name, id, r.User)
		}
	}

	return printBillingUser(ctx, db, pcfg, id)
}

// printBillingUser: the one line prostate and prouser share.
func printBillingUser(ctx context.Context, db *pgxpool.Pool, pcfg partner.Config, id uuid.UUID) error {
	if pcfg.ObfsUUID == uuid.Nil {
		fmt.Println("billing user: unknown here (OBFS_UUID not set, run with the knobs of ckpro.env)")

		return nil
	}

	user, bound, err := billinguser.UserOf(ctx, db, pcfg, id)
	if err != nil {
		return err
	}

	if bound {
		fmt.Printf("billing user: %s (bound; own id %s has no user at the partner)\n", user, pcfg.UserID(id))
	} else {
		fmt.Printf("billing user: %s (own id)\n", user)
	}

	// what the partner knows, when the admin API is configured
	if pcfg.IssueStyle() != partner.IssueStyleAdmin {
		return nil
	}

	client, err := partner.New(pcfg, nil)
	if err != nil {
		return nil
	}

	switch u, err := client.LookupUserByID(ctx, user); {
	case err == nil:
		fmt.Printf("partner: user db %d, created %s, Telegram id on file: %v\n", u.DBID, u.Created, u.TelegramID != "")
	case errors.Is(err, partner.ErrNoBillingUser):
		fmt.Println("partner: no such user yet (never reserved)")
	default:
		fmt.Printf("partner: lookup failed: %s\n", err)
	}

	return nil
}
