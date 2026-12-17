// Package procards hands out Generator Card gift links (RuDo Pay, see
// embassy-tgbot/context/CARDS.md) to paid PRO brigadiers.
//
// The pool is the provider's CSV export (columns id, url, ...), imported with
// proctl card -import into head.pro_cards. A brigade gets one link, once, when
// it becomes paid PRO: protrial hands it out in the claim transaction of a VIP
// upgrade, ckpro sweeps every other brigade in state paid (manual proon after
// a payment, a trial that was paid for). The link goes to the brigadier's chat
// as the push pro.card (stage push_pro_card in the PRO flow) through the push
// variable card_url; the row is marked given (active = false, brigade_id,
// telegram_id, given_at) in the same transaction, so a link never leaves the
// pool twice. One link per chat as well: the provider keys its gift per user.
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
	// EventCard is the push event; the bot renders stage push_pro_card.
	EventCard = "pro.card"
	// ActionCard is the journal event_name in brigadier_pro_actions.
	ActionCard = "card"
	// VarCardURL is the push variable that carries the link ({{card_url}}).
	VarCardURL = "card_url"
)

var (
	ErrPoolEmpty   = errors.New("no free card in the pool")
	ErrHasCard     = errors.New("brigade already has a card")
	ErrChatHasCard = errors.New("chat already got a card")
	ErrNoChat      = errors.New("brigade has no telegram chat")
	ErrNotFree     = errors.New("card is not in the pool")
	ErrBadCSV      = errors.New("bad csv")
)

// Card is one row of head.pro_cards.
type Card struct {
	CardID     int64
	GiftID     string
	Link       string
	Batch      string
	Note       string
	Active     bool
	ImportedAt time.Time
	BrigadeID  pgtype.UUID
	TelegramID pgtype.Int8
	GivenAt    pgtype.Timestamp
}

// Status: free (in the pool), given, or disabled (taken out by hand).
func (c Card) Status() string {
	switch {
	case c.BrigadeID.Valid:
		return "given"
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

// Stats counts the pool.
type Stats struct {
	Free, Given, Disabled int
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
INSERT INTO head.pro_cards (gift_id, link, batch)
VALUES ($1, $2, $3)
ON CONFLICT (link) DO NOTHING
`
	sqlCardOfBrigade = `
SELECT card_id, gift_id, link, batch, note, active, imported_at, brigade_id, telegram_id, given_at
FROM head.pro_cards
WHERE brigade_id = $1
`
	sqlCardOfChat = `
SELECT card_id FROM head.pro_cards WHERE telegram_id = $1 LIMIT 1
`
	sqlPickFree = `
SELECT card_id, gift_id, link, batch
FROM head.pro_cards
WHERE active AND brigade_id IS NULL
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
	sqlStats = `
SELECT
	count(*) FILTER (WHERE active AND brigade_id IS NULL),
	count(*) FILTER (WHERE brigade_id IS NOT NULL),
	count(*) FILTER (WHERE NOT active AND brigade_id IS NULL)
FROM head.pro_cards
`
	sqlList = `
SELECT card_id, gift_id, link, batch, note, active, imported_at, brigade_id, telegram_id, given_at
FROM head.pro_cards
WHERE ($1 = '' OR ($1 = 'free' AND active AND brigade_id IS NULL) OR ($1 = 'given' AND brigade_id IS NOT NULL) OR ($1 = 'disabled' AND NOT active AND brigade_id IS NULL))
ORDER BY card_id
LIMIT $2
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

// Import adds the links to the pool; a link the table already holds is left
// as it is (given or not) and counted as a duplicate.
func Import(ctx context.Context, db *pgxpool.Pool, rows []ImportRow, batch string) (ImportStats, error) {
	st := ImportStats{Read: len(rows)}

	tx, err := db.Begin(ctx)
	if err != nil {
		return st, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)

	for _, r := range rows {
		tag, err := tx.Exec(ctx, sqlInsert, r.GiftID, r.Link, batch)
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

// Give hands one free card to the brigade inside the caller's transaction:
// marks it given, queues the push pro.card with card_url to the chat and
// journals it. Refuses with ErrHasCard / ErrChatHasCard when the brigade or the
// chat already got one (the chat case is journaled, so a sweep never retries
// it), with ErrPoolEmpty when nothing is left (not journaled: retried once the
// pool is refilled). None of the refusals fails a statement, so the
// transaction stays usable.
func Give(ctx context.Context, tx pgx.Tx, brigadeID uuid.UUID, telegramID int64, now time.Time, info string) (Card, error) {
	if telegramID == 0 {
		return Card{}, ErrNoChat
	}

	if c, ok, err := cardOf(ctx, tx, brigadeID); err != nil {
		return Card{}, err
	} else if ok {
		return c, ErrHasCard
	}

	var other int64

	err := tx.QueryRow(ctx, sqlCardOfChat, telegramID).Scan(&other)
	switch {
	case err == nil:
		if _, err := tx.Exec(ctx, sqlAddAction, brigadeID, ActionCard,
			fmt.Sprintf("skipped: chat %d already got card %d (%s)", telegramID, other, info)); err != nil {
			return Card{}, fmt.Errorf("journal skip: %w", err)
		}

		return Card{CardID: other}, ErrChatHasCard
	case errors.Is(err, pgx.ErrNoRows):
	default:
		return Card{}, fmt.Errorf("card of chat: %w", err)
	}

	var c Card

	err = tx.QueryRow(ctx, sqlPickFree).Scan(&c.CardID, &c.GiftID, &c.Link, &c.Batch)
	if errors.Is(err, pgx.ErrNoRows) {
		return Card{}, ErrPoolEmpty
	}

	if err != nil {
		return Card{}, fmt.Errorf("pick: %w", err)
	}

	if _, err := tx.Exec(ctx, sqlMarkGiven, c.CardID, brigadeID, telegramID, now); err != nil {
		return Card{}, fmt.Errorf("mark given: %w", err)
	}

	if _, err := tx.Exec(ctx, sqlQueuePush, brigadeID, EventCard, map[string]string{VarCardURL: c.Link}); err != nil {
		return Card{}, fmt.Errorf("queue push: %w", err)
	}

	if _, err := tx.Exec(ctx, sqlAddAction, brigadeID, ActionCard,
		fmt.Sprintf("card %d batch %q given to chat %d (%s)", c.CardID, c.Batch, telegramID, info)); err != nil {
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

// Count sizes the pool.
func Count(ctx context.Context, db *pgxpool.Pool) (Stats, error) {
	var st Stats
	if err := db.QueryRow(ctx, sqlStats).Scan(&st.Free, &st.Given, &st.Disabled); err != nil {
		return st, fmt.Errorf("stats: %w", err)
	}

	return st, nil
}

// List returns cards by status ("" = all, "free", "given", "disabled").
func List(ctx context.Context, db *pgxpool.Pool, status string, limit int) ([]Card, error) {
	rows, err := db.Query(ctx, sqlList, status, limit)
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
	err := row.Scan(&c.CardID, &c.GiftID, &c.Link, &c.Batch, &c.Note, &c.Active, &c.ImportedAt, &c.BrigadeID, &c.TelegramID, &c.GivenAt)

	return c, err
}
