// Package procards hands out Generator Card gift links (RuDo Pay, see
// embassy-tgbot/context/CARDS.md) to paid PRO brigadiers and, by hand, to
// lists of Telegram ids.
//
// A pool is the provider's CSV export (columns id, url, ...), imported with
// proctl card -import into head.pro_cards. The PRO pool (pool 'pro', patch
// 030) serves the PRO hand-out: a brigade gets one link, once, when it
// becomes paid PRO: protrial hands it out in the claim transaction of a VIP
// upgrade, ckpro sweeps every other brigade in state paid (manual proon after
// a payment, a trial that was paid for). The link goes to the brigadier's chat
// as the push pro.card (stage push_pro_card in the PRO flow) through the push
// variable card_url; the row is marked given (active = false, brigade_id,
// telegram_id, given_at) in the same transaction, so a link never leaves the
// pool twice. One link per chat as well: the provider keys its gift per user.
//
// Any other pool is a hand campaign (proctl card -import -pool <name>, then
// proctl card -gift): a link per Telegram id of the list, delivered as the
// push pro.card_gift (stage push_pro_card_gift) to the chat's brigade. The
// sweep never touches such a pool, and a campaign never spends the PRO stock.
// A chat the ministry has no brigade for can still get a card directly
// (GiftDirect: marked given on the Telegram id alone, no push; the operator
// sends the message with the bot token, and Release puts the card back when
// the bot could not deliver).
package procards

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// EventCard is the push event of the PRO hand-out; the bot renders stage push_pro_card.
	EventCard = "pro.card"
	// EventCardGift is the push event of a hand campaign (stage push_pro_card_gift).
	// The pro. prefix is routing, not meaning: readpush resolves pro.* pushes
	// through all three chat tables, and the bot looks pro.* stages up in the
	// PRO flow, where push_pro_card lives too.
	EventCardGift = "pro.card_gift"
	// ActionCard is the journal event_name in brigadier_pro_actions, for both.
	ActionCard = "card"
	// VarCardURL is the push variable that carries the link ({{card_url}}).
	VarCardURL = "card_url"
	// PoolPro is the pool of the PRO hand-out; every other pool is a campaign.
	PoolPro = "pro"
)

var (
	ErrPoolEmpty   = errors.New("no free card in the pool")
	ErrHasCard     = errors.New("brigade already has a card")
	ErrChatHasCard = errors.New("chat already got a card")
	ErrNoChat      = errors.New("brigade has no telegram chat")
	ErrNoBrigade   = errors.New("no brigade of this chat in the ministry")
	ErrNotFree     = errors.New("card is not in the pool")
	ErrNotDirect   = errors.New("card is not a direct hand-out")
	ErrBadCSV      = errors.New("bad csv")
	ErrBadPool     = errors.New("bad pool name")
)

// Card is one row of head.pro_cards.
type Card struct {
	CardID     int64
	GiftID     string
	Link       string
	Pool       string
	Batch      string
	Note       string
	Active     bool
	ImportedAt time.Time
	BrigadeID  pgtype.UUID
	TelegramID pgtype.Int8
	GivenAt    pgtype.Timestamp
}

// Status: free (in the pool), given (to a brigade, with a push), direct (to a
// Telegram id without a brigade, sent by hand), or disabled (taken out by hand).
func (c Card) Status() string {
	switch {
	case c.BrigadeID.Valid:
		return "given"
	case c.TelegramID.Valid:
		return "direct"
	case c.Active:
		return "free"
	default:
		return "disabled"
	}
}

// ImportRow is one link of the provider's file.
type ImportRow struct {
	GiftID string
	Link   string
}

// ImportStats counts one import.
type ImportStats struct {
	Read       int // valid rows in the file (after in-file dedupe)
	Inserted   int
	Duplicates int // links the table already had
}

// Stats counts one pool.
type Stats struct {
	Free, Given, Disabled int
}

// PoolStats is one row of Pools.
type PoolStats struct {
	Pool string
	Stats
}

// GiftResult is what Gift did (or, on a dry run, would do) for one chat.
type GiftResult struct {
	Card      Card
	BrigadeID uuid.UUID
	Brigadier string // the brigade's name, for the operator's eyes
	Deleted   bool   // the chat's only brigades are deleted: the push still reaches the chat
}

// SweepResult is what one ckpro sweep did.
type SweepResult struct {
	Given     int
	Skipped   int  // permanent skips journaled (chat already has a card)
	PoolEmpty bool // a paid brigade waited and the pool had nothing
	Free      int  // free cards left after the sweep
}

const (
	sqlInsert = `
INSERT INTO head.pro_cards (gift_id, link, pool, batch)
VALUES ($1, $2, $3, $4)
ON CONFLICT (link) DO NOTHING
`
	sqlCardOfBrigade = `
SELECT card_id, gift_id, link, pool, batch, note, active, imported_at, brigade_id, telegram_id, given_at
FROM head.pro_cards
WHERE brigade_id = $1
`
	sqlCardOfChat = `
SELECT card_id, given_at FROM head.pro_cards WHERE telegram_id = $1 LIMIT 1
`
	sqlPickFree = `
SELECT card_id, gift_id, link, pool, batch
FROM head.pro_cards
WHERE active AND brigade_id IS NULL AND pool = $1
ORDER BY card_id
FOR UPDATE SKIP LOCKED
LIMIT 1
`
	sqlMarkGiven = `
UPDATE head.pro_cards
SET active = false, brigade_id = $2, telegram_id = $3, given_at = $4
WHERE card_id = $1
`
	sqlQueuePush = `
INSERT INTO head.push_messages (brigade_id, event_type, vars)
VALUES ($1, $2, $3)
ON CONFLICT (brigade_id, event_type) DO UPDATE SET vars = EXCLUDED.vars, sent_at = NULL
`
	sqlAddAction = `
INSERT INTO head.brigadier_pro_actions (brigade_id, event_time, event_name, event_info)
VALUES ($1, clock_timestamp() AT TIME ZONE 'UTC', $2, $3)
`
	// given = to a brigade (push) or directly to a Telegram id; disabled = out of
	// the pool by hand, nobody got it.
	sqlStats = `
SELECT
	count(*) FILTER (WHERE active AND brigade_id IS NULL),
	count(*) FILTER (WHERE brigade_id IS NOT NULL OR telegram_id IS NOT NULL),
	count(*) FILTER (WHERE NOT active AND brigade_id IS NULL AND telegram_id IS NULL)
FROM head.pro_cards
WHERE pool = $1
`
	sqlPools = `
SELECT
	pool,
	count(*) FILTER (WHERE active AND brigade_id IS NULL),
	count(*) FILTER (WHERE brigade_id IS NOT NULL OR telegram_id IS NOT NULL),
	count(*) FILTER (WHERE NOT active AND brigade_id IS NULL AND telegram_id IS NULL)
FROM head.pro_cards
GROUP BY pool
ORDER BY (pool = 'pro') DESC, pool
`
	sqlList = `
SELECT card_id, gift_id, link, pool, batch, note, active, imported_at, brigade_id, telegram_id, given_at
FROM head.pro_cards
WHERE ($1 = ''
	OR ($1 = 'free' AND active AND brigade_id IS NULL)
	OR ($1 = 'given' AND (brigade_id IS NOT NULL OR telegram_id IS NOT NULL))
	OR ($1 = 'direct' AND brigade_id IS NULL AND telegram_id IS NOT NULL)
	OR ($1 = 'disabled' AND NOT active AND brigade_id IS NULL AND telegram_id IS NULL))
  AND ($3 = '' OR pool = $3)
ORDER BY card_id
LIMIT $2
`
	// A direct hand-out: the card leaves the pool on the Telegram id alone.
	sqlMarkDirect = `
UPDATE head.pro_cards
SET active = false, telegram_id = $2, given_at = $3, note = $4
WHERE card_id = $1 AND active AND brigade_id IS NULL
`
	// Release undoes a direct hand-out the bot could not deliver; a card given
	// to a brigade (with its push and journal) is not released this way.
	sqlRelease = `
UPDATE head.pro_cards
SET active = true, telegram_id = NULL, given_at = NULL, note = $2
WHERE card_id = $1 AND brigade_id IS NULL AND telegram_id IS NOT NULL
`
	// The brigade a hand campaign sends to: the chat's live brigade with the
	// newest chat record (a person may own several brigades, and a deleted one
	// may be re-created); only when every brigade of the chat is deleted, the
	// newest deleted one, since readpush delivers to the chat regardless.
	sqlBrigadeOfChat = `
SELECT t.brigade_id, b.brigadier, d.brigade_id IS NOT NULL
FROM (
	SELECT brigade_id, telegram_id, update_time FROM head.pro_telegram_ids
	UNION ALL
	SELECT brigade_id, telegram_id, update_time FROM head.vip_telegram_ids
	UNION ALL
	SELECT brigade_id, telegram_id, update_time FROM head.free_telegram_ids
) t
JOIN head.brigadiers b ON b.brigade_id = t.brigade_id
LEFT JOIN head.deleted_brigadiers d ON d.brigade_id = t.brigade_id
WHERE t.telegram_id = $1
ORDER BY (d.brigade_id IS NULL) DESC, t.update_time DESC
LIMIT 1
`
	sqlDisable = `
UPDATE head.pro_cards
SET active = false, note = CASE WHEN $2 = '' THEN note ELSE $2 END
WHERE card_id = $1 AND active AND brigade_id IS NULL
`
	// The chat of a brigade, as readpush resolves it for pro.* pushes.
	sqlChatOf = `
SELECT COALESCE(pt.telegram_id, vt.telegram_id, ft.telegram_id), COALESCE(pt.lang, vt.lang, ft.lang, 'ru')
FROM head.brigadiers_ids b
LEFT JOIN head.pro_telegram_ids pt ON pt.brigade_id = b.brigade_id
LEFT JOIN head.vip_telegram_ids vt ON vt.brigade_id = b.brigade_id
LEFT JOIN head.free_telegram_ids ft ON ft.brigade_id = b.brigade_id
WHERE b.brigade_id = $1
`
	// Paid PRO brigades without a card: alive, in a running paid period, with a
	// chat to send to, never handled before (a journaled skip is final).
	sqlWaiting = `
SELECT bp.brigade_id, COALESCE(pt.telegram_id, vt.telegram_id, ft.telegram_id)
FROM head.brigadier_pro bp
LEFT JOIN head.deleted_brigadiers d ON d.brigade_id = bp.brigade_id
LEFT JOIN head.pro_cards c ON c.brigade_id = bp.brigade_id
LEFT JOIN head.pro_telegram_ids pt ON pt.brigade_id = bp.brigade_id
LEFT JOIN head.vip_telegram_ids vt ON vt.brigade_id = bp.brigade_id
LEFT JOIN head.free_telegram_ids ft ON ft.brigade_id = bp.brigade_id
WHERE d.brigade_id IS NULL
  AND bp.state = 'paid'
  AND (bp.paid_until IS NULL OR bp.paid_until > $1)
  AND c.card_id IS NULL
  AND COALESCE(pt.telegram_id, vt.telegram_id, ft.telegram_id) IS NOT NULL
  AND NOT EXISTS (SELECT 1 FROM head.brigadier_pro_actions a WHERE a.brigade_id = bp.brigade_id AND a.event_name = $2)
ORDER BY bp.update_time
LIMIT $3
`
)

// ParseCSV reads the provider's export. With a header row the url (or link)
// column carries the link and the id (or gift_id) column the provider's id;
// without one, the first cell of each row that starts with http is the link.
// Rows without a link are skipped, a link repeated in the file counts once.
func ParseCSV(r io.Reader) ([]ImportRow, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("read: %w", err)
	}

	raw = bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))

	cr := csv.NewReader(bytes.NewReader(raw))
	cr.FieldsPerRecord = -1
	cr.LazyQuotes = true
	cr.TrimLeadingSpace = true

	records, err := cr.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBadCSV, err)
	}

	if len(records) == 0 {
		return nil, fmt.Errorf("%w: empty file", ErrBadCSV)
	}

	linkCol, idCol := -1, -1
	for i, h := range records[0] {
		switch strings.ToLower(strings.TrimSpace(h)) {
		case "url", "link", "card_url", "gift_url":
			if linkCol < 0 {
				linkCol = i
			}
		case "id", "gift_id", "card_id":
			if idCol < 0 {
				idCol = i
			}
		}
	}

	body := records[1:]
	if linkCol < 0 {
		// no header: find the link column in the first row
		for i, c := range records[0] {
			if isLink(c) {
				linkCol = i
				idCol = -1
				body = records

				break
			}
		}
	}

	if linkCol < 0 {
		return nil, fmt.Errorf("%w: no url/link column and no http cell in the first row", ErrBadCSV)
	}

	seen := make(map[string]bool, len(body))
	rows := make([]ImportRow, 0, len(body))

	for _, rec := range body {
		if linkCol >= len(rec) {
			continue
		}

		link := strings.TrimSpace(rec[linkCol])
		if !isLink(link) || seen[link] {
			continue
		}

		seen[link] = true

		row := ImportRow{Link: link}
		if idCol >= 0 && idCol < len(rec) {
			row.GiftID = strings.TrimSpace(rec[idCol])
		}

		rows = append(rows, row)
	}

	if len(rows) == 0 {
		return nil, fmt.Errorf("%w: no links", ErrBadCSV)
	}

	return rows, nil
}

func isLink(s string) bool {
	s = strings.ToLower(strings.TrimSpace(s))

	return strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://")
}

// ValidPool: a pool name is one word of letters, digits, '-', '_' and '.'.
func ValidPool(pool string) bool {
	if pool == "" || len(pool) > 64 {
		return false
	}

	for _, r := range pool {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
		default:
			return false
		}
	}

	return true
}

// Import adds the links to the pool; a link the table already holds is left
// as it is (given or not, whatever its pool) and counted as a duplicate.
func Import(ctx context.Context, db *pgxpool.Pool, rows []ImportRow, pool, batch string) (ImportStats, error) {
	st := ImportStats{Read: len(rows)}
	if !ValidPool(pool) {
		return st, fmt.Errorf("%w: %q", ErrBadPool, pool)
	}

	tx, err := db.Begin(ctx)
	if err != nil {
		return st, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)

	for _, r := range rows {
		tag, err := tx.Exec(ctx, sqlInsert, r.GiftID, r.Link, pool, batch)
		if err != nil {
			return st, fmt.Errorf("insert: %w", err)
		}

		if tag.RowsAffected() == 0 {
			st.Duplicates++
		} else {
			st.Inserted++
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return st, fmt.Errorf("commit: %w", err)
	}

	return st, nil
}

// Give hands one free card of the PRO pool to the brigade inside the caller's
// transaction: marks it given, queues the push pro.card with card_url to the
// chat and journals it. Refuses with ErrHasCard / ErrChatHasCard when the
// brigade or the chat already got one (the chat case is journaled, so a sweep
// never retries it), with ErrPoolEmpty when nothing is left (not journaled:
// retried once the pool is refilled). None of the refusals fails a statement,
// so the transaction stays usable.
func Give(ctx context.Context, tx pgx.Tx, brigadeID uuid.UUID, telegramID int64, now time.Time, info string) (Card, error) {
	return give(ctx, tx, PoolPro, EventCard, brigadeID, telegramID, now, info)
}

func give(ctx context.Context, tx pgx.Tx, pool, event string, brigadeID uuid.UUID, telegramID int64, now time.Time, info string) (Card, error) {
	if telegramID == 0 {
		return Card{}, ErrNoChat
	}

	if c, ok, err := cardOf(ctx, tx, brigadeID); err != nil {
		return Card{}, err
	} else if ok {
		return c, ErrHasCard
	}

	var (
		other   int64
		givenAt pgtype.Timestamp
	)

	err := tx.QueryRow(ctx, sqlCardOfChat, telegramID).Scan(&other, &givenAt)
	switch {
	case err == nil:
		if _, err := tx.Exec(ctx, sqlAddAction, brigadeID, ActionCard,
			fmt.Sprintf("skipped: chat %d already got card %d (%s)", telegramID, other, info)); err != nil {
			return Card{}, fmt.Errorf("journal skip: %w", err)
		}

		return Card{CardID: other, GivenAt: givenAt}, ErrChatHasCard
	case errors.Is(err, pgx.ErrNoRows):
	default:
		return Card{}, fmt.Errorf("card of chat: %w", err)
	}

	var c Card

	err = tx.QueryRow(ctx, sqlPickFree, pool).Scan(&c.CardID, &c.GiftID, &c.Link, &c.Pool, &c.Batch)
	if errors.Is(err, pgx.ErrNoRows) {
		return Card{}, ErrPoolEmpty
	}

	if err != nil {
		return Card{}, fmt.Errorf("pick: %w", err)
	}

	if _, err := tx.Exec(ctx, sqlMarkGiven, c.CardID, brigadeID, telegramID, now); err != nil {
		return Card{}, fmt.Errorf("mark given: %w", err)
	}

	if _, err := tx.Exec(ctx, sqlQueuePush, brigadeID, event, map[string]string{VarCardURL: c.Link}); err != nil {
		return Card{}, fmt.Errorf("queue push: %w", err)
	}

	if _, err := tx.Exec(ctx, sqlAddAction, brigadeID, ActionCard,
		fmt.Sprintf("card %d pool %q batch %q given to chat %d (%s)", c.CardID, c.Pool, c.Batch, telegramID, info)); err != nil {
		return Card{}, fmt.Errorf("journal: %w", err)
	}

	c.Active = false
	c.BrigadeID = pgtype.UUID{Bytes: brigadeID, Valid: true}
	c.TelegramID = pgtype.Int8{Int64: telegramID, Valid: true}
	c.GivenAt = pgtype.Timestamp{Time: now, Valid: true}

	return c, nil
}

// GiveToBrigade resolves the brigade's chat like readpush does and hands a
// card out in its own transaction (proctl card -give, the sweep).
func GiveToBrigade(ctx context.Context, db *pgxpool.Pool, brigadeID uuid.UUID, now time.Time, info string) (Card, error) {
	tgid, _, err := ChatOf(ctx, db, brigadeID)
	if err != nil {
		return Card{}, err
	}

	tx, err := db.Begin(ctx)
	if err != nil {
		return Card{}, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)

	c, err := Give(ctx, tx, brigadeID, tgid, now, info)
	if err != nil && !errors.Is(err, ErrChatHasCard) {
		return c, err
	}

	if cerr := tx.Commit(ctx); cerr != nil {
		return Card{}, fmt.Errorf("commit: %w", cerr)
	}

	return c, err
}

// Gift hands one card of a campaign pool to the brigade of a (covered)
// Telegram id, in its own transaction: the chat's brigade is looked up in the
// three chat tables, the card is marked given, the push pro.card_gift with
// card_url is queued and the journal written, like Give. ErrNoBrigade when the
// ministry knows no brigade of the chat (the person never started the bot, or
// registered before the chat ids were kept), ErrChatHasCard / ErrHasCard when
// the chat already got a card from any pool (the chat case is journaled),
// ErrPoolEmpty when the pool is spent, ErrBadPool for the PRO pool, which a
// campaign may not spend. With dry everything is done and rolled back, so the
// result says what a real run would do and nothing is written.
func Gift(ctx context.Context, db *pgxpool.Pool, pool string, telegramID int64, now time.Time, info string, dry bool) (GiftResult, error) {
	var res GiftResult

	if !ValidPool(pool) || pool == PoolPro {
		return res, fmt.Errorf("%w: %q (a campaign needs its own pool, not %q)", ErrBadPool, pool, PoolPro)
	}

	if telegramID == 0 {
		return res, ErrNoChat
	}

	tx, err := db.Begin(ctx)
	if err != nil {
		return res, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)

	err = tx.QueryRow(ctx, sqlBrigadeOfChat, telegramID).Scan(&res.BrigadeID, &res.Brigadier, &res.Deleted)
	if errors.Is(err, pgx.ErrNoRows) {
		return res, ErrNoBrigade
	}
	if err != nil {
		return res, fmt.Errorf("brigade of chat: %w", err)
	}

	res.Card, err = give(ctx, tx, pool, EventCardGift, res.BrigadeID, telegramID, now, info)
	if err != nil && !errors.Is(err, ErrChatHasCard) {
		return res, err
	}

	if dry {
		return res, err
	}

	if cerr := tx.Commit(ctx); cerr != nil {
		return res, fmt.Errorf("commit: %w", cerr)
	}

	return res, err
}

// GiftDirect hands one card of a campaign pool to a (covered) Telegram id the
// ministry has no brigade for: the card is marked given on the id alone, no
// push is queued (readpush needs a brigade), nothing is journaled. The caller
// delivers the message itself with the bot token and calls Release for every
// card the bot could not deliver. Same refusals as Gift except ErrNoBrigade;
// with dry everything is rolled back.
func GiftDirect(ctx context.Context, db *pgxpool.Pool, pool string, telegramID int64, now time.Time, info string, dry bool) (Card, error) {
	if !ValidPool(pool) || pool == PoolPro {
		return Card{}, fmt.Errorf("%w: %q (a campaign needs its own pool, not %q)", ErrBadPool, pool, PoolPro)
	}

	if telegramID == 0 {
		return Card{}, ErrNoChat
	}

	tx, err := db.Begin(ctx)
	if err != nil {
		return Card{}, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)

	var (
		other   int64
		givenAt pgtype.Timestamp
	)

	err = tx.QueryRow(ctx, sqlCardOfChat, telegramID).Scan(&other, &givenAt)
	switch {
	case err == nil:
		return Card{CardID: other, GivenAt: givenAt}, ErrChatHasCard
	case errors.Is(err, pgx.ErrNoRows):
	default:
		return Card{}, fmt.Errorf("card of chat: %w", err)
	}

	var c Card

	err = tx.QueryRow(ctx, sqlPickFree, pool).Scan(&c.CardID, &c.GiftID, &c.Link, &c.Pool, &c.Batch)
	if errors.Is(err, pgx.ErrNoRows) {
		return Card{}, ErrPoolEmpty
	}

	if err != nil {
		return Card{}, fmt.Errorf("pick: %w", err)
	}

	note := fmt.Sprintf("direct to chat %d at %s (%s)", telegramID, now.Format(time.RFC3339), info)
	if _, err := tx.Exec(ctx, sqlMarkDirect, c.CardID, telegramID, now, note); err != nil {
		return Card{}, fmt.Errorf("mark direct: %w", err)
	}

	c.Active = false
	c.Note = note
	c.TelegramID = pgtype.Int8{Int64: telegramID, Valid: true}
	c.GivenAt = pgtype.Timestamp{Time: now, Valid: true}

	if dry {
		return c, nil
	}

	if err := tx.Commit(ctx); err != nil {
		return Card{}, fmt.Errorf("commit: %w", err)
	}

	return c, nil
}

// Release puts a direct hand-out back into its pool (the bot could not deliver
// the message). ErrNotDirect for a free, disabled or brigade-given card.
func Release(ctx context.Context, db *pgxpool.Pool, cardID int64, note string) error {
	tag, err := db.Exec(ctx, sqlRelease, cardID, note)
	if err != nil {
		return fmt.Errorf("release: %w", err)
	}

	if tag.RowsAffected() == 0 {
		return fmt.Errorf("card %d: %w", cardID, ErrNotDirect)
	}

	return nil
}

// ChatOf is the (covered) Telegram id and language a pro.* push would go to.
func ChatOf(ctx context.Context, db *pgxpool.Pool, brigadeID uuid.UUID) (int64, string, error) {
	var (
		tgid pgtype.Int8
		lang string
	)

	if err := db.QueryRow(ctx, sqlChatOf, brigadeID).Scan(&tgid, &lang); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, "", fmt.Errorf("brigade %s: not found", brigadeID)
		}

		return 0, "", fmt.Errorf("chat of %s: %w", brigadeID, err)
	}

	if !tgid.Valid {
		return 0, "", ErrNoChat
	}

	return tgid.Int64, lang, nil
}

// Sweep hands cards to the paid brigades that have none yet, at most max of
// them, and stops at the first empty pool.
func Sweep(ctx context.Context, db *pgxpool.Pool, now time.Time, max int) (SweepResult, error) {
	var res SweepResult

	rows, err := db.Query(ctx, sqlWaiting, now, ActionCard, max)
	if err != nil {
		return res, fmt.Errorf("waiting: %w", err)
	}

	type waiting struct {
		id   uuid.UUID
		tgid int64
	}

	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (waiting, error) {
		var w waiting
		err := row.Scan(&w.id, &w.tgid)

		return w, err
	})
	if err != nil {
		return res, fmt.Errorf("collect: %w", err)
	}

	for _, w := range list {
		tx, err := db.Begin(ctx)
		if err != nil {
			return res, fmt.Errorf("begin: %w", err)
		}

		_, err = Give(ctx, tx, w.id, w.tgid, now, "ckpro sweep")

		switch {
		case err == nil:
			res.Given++
		case errors.Is(err, ErrChatHasCard):
			res.Skipped++
		case errors.Is(err, ErrPoolEmpty):
			tx.Rollback(ctx)
			res.PoolEmpty = true
		case errors.Is(err, ErrHasCard):
			tx.Rollback(ctx)

			continue
		default:
			tx.Rollback(ctx)

			return res, fmt.Errorf("give %s: %w", w.id, err)
		}

		if res.PoolEmpty {
			break
		}

		if err := tx.Commit(ctx); err != nil {
			return res, fmt.Errorf("commit %s: %w", w.id, err)
		}
	}

	st, err := Count(ctx, db)
	if err != nil {
		return res, err
	}

	res.Free = st.Free

	return res, nil
}

// Count sizes the PRO pool (the sweep's stock).
func Count(ctx context.Context, db *pgxpool.Pool) (Stats, error) {
	return CountPool(ctx, db, PoolPro)
}

// CountPool sizes one pool.
func CountPool(ctx context.Context, db *pgxpool.Pool, pool string) (Stats, error) {
	var st Stats
	if err := db.QueryRow(ctx, sqlStats, pool).Scan(&st.Free, &st.Given, &st.Disabled); err != nil {
		return st, fmt.Errorf("stats: %w", err)
	}

	return st, nil
}

// Pools sizes every pool, the PRO pool first.
func Pools(ctx context.Context, db *pgxpool.Pool) ([]PoolStats, error) {
	rows, err := db.Query(ctx, sqlPools)
	if err != nil {
		return nil, fmt.Errorf("pools: %w", err)
	}

	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (PoolStats, error) {
		var p PoolStats
		err := row.Scan(&p.Pool, &p.Free, &p.Given, &p.Disabled)

		return p, err
	})
}

// List returns cards by status ("" = all, "free", "given", "direct", "disabled")
// and pool ("" = every pool).
func List(ctx context.Context, db *pgxpool.Pool, status, pool string, limit int) ([]Card, error) {
	rows, err := db.Query(ctx, sqlList, status, limit, pool)
	if err != nil {
		return nil, fmt.Errorf("list: %w", err)
	}

	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Card, error) { return scanCard(row) })
}

// ForBrigade is the card a brigade got, if any.
func ForBrigade(ctx context.Context, db *pgxpool.Pool, brigadeID uuid.UUID) (Card, bool, error) {
	return cardOf(ctx, db, brigadeID)
}

// Disable takes a free card out of the pool (a dead link, a card used
// elsewhere). A given card cannot be disabled: ErrNotFree.
func Disable(ctx context.Context, db *pgxpool.Pool, cardID int64, note string) error {
	tag, err := db.Exec(ctx, sqlDisable, cardID, note)
	if err != nil {
		return fmt.Errorf("disable: %w", err)
	}

	if tag.RowsAffected() == 0 {
		return fmt.Errorf("card %d: %w", cardID, ErrNotFree)
	}

	return nil
}

type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func cardOf(ctx context.Context, q querier, brigadeID uuid.UUID) (Card, bool, error) {
	c, err := scanCard(q.QueryRow(ctx, sqlCardOfBrigade, brigadeID))
	if errors.Is(err, pgx.ErrNoRows) {
		return Card{}, false, nil
	}

	if err != nil {
		return Card{}, false, fmt.Errorf("card of brigade: %w", err)
	}

	return c, true, nil
}

type scanner interface {
	Scan(dest ...any) error
}

func scanCard(row scanner) (Card, error) {
	var c Card
	err := row.Scan(&c.CardID, &c.GiftID, &c.Link, &c.Pool, &c.Batch, &c.Note, &c.Active, &c.ImportedAt, &c.BrigadeID, &c.TelegramID, &c.GivenAt)

	return c, err
}
