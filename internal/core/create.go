package core

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/vpngen/keydesk/gen/models"
	"github.com/vpngen/keydesk/keydesk"
	"github.com/vpngen/wordsgens/namesgenerator"
	"golang.org/x/crypto/ssh"

	dcmgmt "github.com/vpngen/dc-mgmt"
)

const DefaultRealmsPort = 22

const (
	RealmConnectMaxAttempts  = 3
	RealmConnectSleepTimeout = 2 * time.Second
	RealmSelectMaxAttempts   = 3
)

var (
	ErrBrigadeAlreadyLocated = errors.New("brigade already located")
	ErrAttemptLimitExceeded  = errors.New("attempt limit exceeded")
	ErrDraftRealmNotFound    = errors.New("draft realm not found")
	// ErrNoFreeSlots - the realm answered 507: no pair with a free slot
	// matches the request (for a PRO brigade: the PRO networks are full).
	ErrNoFreeSlots = errors.New("no free slots on the realm")
	// ErrNoRealm - the partner has no active realm open for registrations.
	ErrNoRealm = errors.New("no realm open for registrations")
)

// ProCreate - a brigade born PRO (procreate): "addbrigade -pro" places it
// inside the realm's PRO_INTERNAL_NETWORKS only, and the node starts in
// State (trial or paid) until Until (zero = open-ended).
type ProCreate struct {
	State string
	Until time.Time
}

// args - the addbrigade flags; "" for a brigade that is not PRO.
func (p *ProCreate) args() string {
	if p == nil {
		return ""
	}

	s := " -pro"

	if p.State != "" {
		s += " -pro-state " + p.State
	}

	if !p.Until.IsZero() {
		s += " -pro-until " + p.Until.UTC().Format(time.RFC3339)
	}

	return s
}

func MockComposeBrigade(tag string, brigadeID uuid.UUID) (*dcmgmt.Answer, error) {
	fmt.Fprintf(os.Stderr, "%s: mock brigade %s\n", tag, brigadeID)

	fileName := "mock_brigade.conf"
	fileContent := "[Interface]\nPrivateKey = mock\n"

	return &dcmgmt.Answer{
		FreeSlots:   10,
		KeydeskIPv6: netip.MustParseAddr("fe80::1"),
		Answer: keydesk.Answer{
			Code:   http.StatusCreated,
			Desc:   http.StatusText(http.StatusCreated),
			Status: keydesk.AnswerStatusSuccess,
			Configs: models.Newuser{
				WireguardConfig: &models.NewuserWireguardConfig{
					FileName:    &fileName,
					FileContent: &fileContent,
				},
			},
		},
	}, nil
}

func ComposeBrigade(ctx context.Context, db *pgxpool.Pool,
	sshconf *ssh.ClientConfig, tag string,
	vip bool, mock bool, brigadeID uuid.UUID,
	fullname string, person *namesgenerator.Person,
) (*dcmgmt.Answer, error) {
	attempts := 0

	for {
		if attempts++; attempts > RealmSelectMaxAttempts {
			return nil, ErrAttemptLimitExceeded
		}

		realmID, addr, err := DefineBrigadeRealm(ctx, db, brigadeID)
		if err != nil {
			return nil, fmt.Errorf("define realm: %w", err)
		}

		vpnconf, err := callRealmAddBrigade(ctx, sshconf, tag, realmID, addr, vip, nil, mock, brigadeID, fullname, person)
		if err != nil {
			if errors.Is(err, ErrAttemptLimitExceeded) {
				fmt.Fprintf(os.Stderr, "%s: realm %s (%s) unreachable, retrying\n", tag, realmID, addr)
				continue
			}

			return nil, fmt.Errorf("call realm add brigade: %w", err)
		}

		if vpnconf.Status != keydesk.AnswerStatusSuccess {
			fmt.Fprintf(os.Stderr, "%s: realm %s (%s) returned non-success status: %s, retrying\n", tag, realmID, addr, vpnconf.Status)
			continue
		}

		if err := promoteBrigadierRealm(ctx, db, brigadeID, realmID); err != nil {
			return nil, fmt.Errorf("promote realm: %w", err)
		}

		return vpnconf, nil
	}
}

// ComposeBrigadeAt is ComposeBrigade on the realm the caller chose (after
// checking its free PRO slots, say): the draft is stored for that realm,
// there is one attempt and no realm roulette, and the realm's 507 (no pair
// with a free slot) comes back as ErrNoFreeSlots.
func ComposeBrigadeAt(ctx context.Context, db *pgxpool.Pool,
	sshconf *ssh.ClientConfig, tag string,
	realmID uuid.UUID, addr netip.AddrPort, pro *ProCreate, mock bool,
	brigadeID uuid.UUID, fullname string, person *namesgenerator.Person,
) (*dcmgmt.Answer, error) {
	if err := defineBrigadeRealmAt(ctx, db, brigadeID, realmID); err != nil {
		return nil, fmt.Errorf("define realm: %w", err)
	}

	vpnconf, err := callRealmAddBrigade(ctx, sshconf, tag, realmID, addr, false, pro, mock, brigadeID, fullname, person)
	if err != nil {
		return nil, fmt.Errorf("call realm add brigade: %w", err)
	}

	if vpnconf.Status != keydesk.AnswerStatusSuccess {
		if vpnconf.Code == http.StatusInsufficientStorage {
			return nil, fmt.Errorf("realm %s: %w: %s", realmID, ErrNoFreeSlots, vpnconf.Message)
		}

		return nil, fmt.Errorf("realm %s (%s) returned non-success status %s (%d): %s",
			realmID, addr, vpnconf.Status, vpnconf.Code, vpnconf.Message)
	}

	if err := promoteBrigadierRealm(ctx, db, brigadeID, realmID); err != nil {
		return nil, fmt.Errorf("promote realm: %w", err)
	}

	return vpnconf, nil
}

// defineBrigadeRealmAt stores the draft realm relation for a realm the
// caller picked (DefineBrigadeRealm picks one itself).
func defineBrigadeRealmAt(ctx context.Context, db *pgxpool.Pool, brigadeID, realmID uuid.UUID) error {
	tx, err := db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}

	defer tx.Rollback(ctx)

	ok, err := isBrigadeLocated(ctx, tx, brigadeID)
	if err != nil {
		return fmt.Errorf("check realm: %w", err)
	}

	if ok {
		return ErrBrigadeAlreadyLocated
	}

	if err := storeBrigadierDraftRealm(ctx, tx, brigadeID, realmID); err != nil {
		return fmt.Errorf("store realm: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}

	return nil
}

// SelectPartnerRealm - the realm a new brigade of this partner goes to when
// the caller wants to look at the realm before creating anything (the PRO
// free-slot check): pinned when set (PRO_REALM_ID), else the partner's active
// realm open for registrations, first by name. ErrNoRealm when there is none.
func SelectPartnerRealm(ctx context.Context, db *pgxpool.Pool, partnerID uuid.UUID, pinned uuid.UUID) (uuid.UUID, netip.AddrPort, error) {
	const sql = `
	SELECT
		r.realm_id, r.control_ip
	FROM
		head.partners_realms AS pr
		JOIN head.realms AS r ON r.realm_id = pr.realm_id
	WHERE
		pr.partner_id = $1
		AND r.is_active = true
		AND r.open_for_regs = true
		AND ($2::uuid IS NULL OR r.realm_id = $2::uuid)
	ORDER BY r.realm_name
	LIMIT 1
	`

	var pin *uuid.UUID
	if pinned != uuid.Nil {
		pin = &pinned
	}

	var (
		id uuid.UUID
		ip netip.Addr
	)

	if err := db.QueryRow(ctx, sql, partnerID, pin).Scan(&id, &ip); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, netip.AddrPort{}, ErrNoRealm
		}

		return uuid.Nil, netip.AddrPort{}, fmt.Errorf("select: %w", err)
	}

	return id, netip.AddrPortFrom(ip, DefaultRealmsPort), nil
}

// RealmFreeProSlots asks the realm how many free slots its PRO pairs have:
// "get_free_slots -fp -j -ch" counts active pairs inside the realm's
// PRO_INTERNAL_NETWORKS. 0 when the realm has no PRO networks.
func RealmFreeProSlots(ctx context.Context, sshconf *ssh.ClientConfig, tag string, addr netip.AddrPort) (int, error) {
	payload, err := realmOutput(ctx, sshconf, tag, addr, "get_free_slots -fp -j -ch")
	if err != nil {
		return 0, err
	}

	var a struct {
		N int `json:"active_free_slots_pro"`
	}

	if err := json.Unmarshal(payload, &a); err != nil {
		return 0, fmt.Errorf("json unmarshal %q: %w", string(payload), err)
	}

	return a.N, nil
}

// realmOutput runs one dispatcher verb on the realm and returns its chunked
// stdout (the realm tools print one chunked JSON document with -ch).
func realmOutput(ctx context.Context, sshconf *ssh.ClientConfig, tag string, addr netip.AddrPort, cmd string) ([]byte, error) {
	fmt.Fprintf(os.Stderr, "%s: %s#%s -> %s\n", tag, sshconf.User, addr, cmd)

	var (
		client   *ssh.Client
		err      error
		attempts int
	)

	for {
		client, err = ssh.Dial("tcp", addr.String(), sshconf)
		if err == nil {
			break
		}

		fmt.Fprintf(os.Stderr, "%s: ssh dial %s attempt %d: %v\n", tag, addr, attempts+1, err)

		if attempts++; attempts > RealmConnectMaxAttempts {
			return nil, ErrAttemptLimitExceeded
		}

		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("ssh dial: %w", ctx.Err())
		case <-time.After(RealmConnectSleepTimeout):
		}
	}

	defer client.Close()

	session, err := client.NewSession()
	if err != nil {
		return nil, fmt.Errorf("ssh session: %w", err)
	}

	defer session.Close()

	var b, e bytes.Buffer

	session.Stdout = &b
	session.Stderr = &e

	if err := session.Run(cmd); err != nil {
		fmt.Fprintf(os.Stderr, "%s: ssh run stdout: %s stderr: %s\n", tag, b.String(), e.String())

		return nil, fmt.Errorf("ssh run: %w", err)
	}

	payload, err := io.ReadAll(bufio.NewReader(httputil.NewChunkedReader(&b)))
	if err != nil {
		return nil, fmt.Errorf("chunk read: %w", err)
	}

	return payload, nil
}

// decodeRealmAnswer reads the realm's chunked JSON leniently: a tool that
// died with a fatal answer never closed its chunked stream, so the data is
// there and the terminator is not. nil when nothing decodes.
func decodeRealmAnswer(body []byte) *dcmgmt.Answer {
	payload, _ := io.ReadAll(bufio.NewReader(httputil.NewChunkedReader(bytes.NewReader(body))))
	if len(payload) == 0 {
		return nil
	}

	answ := &dcmgmt.Answer{}
	if err := json.Unmarshal(payload, answ); err != nil {
		return nil
	}

	return answ
}

func callRealmAddBrigade(ctx context.Context, sshconf *ssh.ClientConfig, tag string,
	realmID uuid.UUID, addr netip.AddrPort, vip bool, pro *ProCreate, mock bool,
	brigadeUUID uuid.UUID, fullname string, person *namesgenerator.Person,
) (*dcmgmt.Answer, error) {
	fullnameEncoded := base64.StdEncoding.WithPadding(base64.StdPadding).EncodeToString([]byte(fullname))
	personEncoded := base64.StdEncoding.WithPadding(base64.StdPadding).EncodeToString([]byte(person.Name))
	descEncoded := base64.StdEncoding.WithPadding(base64.StdPadding).EncodeToString([]byte(person.Desc))
	urlEncoded := base64.StdEncoding.WithPadding(base64.StdPadding).EncodeToString([]byte(person.URL))

	brigadeID := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(brigadeUUID[:])

	cmd := fmt.Sprintf("addbrigade -ch -j -id %s -name %s -person %s -desc %s -url %s",
		brigadeID,
		fullnameEncoded,
		personEncoded,
		descEncoded,
		urlEncoded,
	)

	if vip {
		cmd += " -vip"
	}

	cmd += pro.args()

	if mock {
		cmd += " -mock"
	}

	fmt.Fprintf(os.Stderr, "%s: %s#%s -> %s\n", tag, sshconf.User, addr, cmd)

	var (
		client   *ssh.Client
		err      error
		attempts int
	)

	for {
		client, err = ssh.Dial("tcp", addr.String(), sshconf)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: ssh dial %s attempt %d: %v\n", tag, addr, attempts+1, err)
			if attempts++; attempts > RealmConnectMaxAttempts {
				return nil, ErrAttemptLimitExceeded
			}

			select {
			case <-ctx.Done():
				return nil, fmt.Errorf("ssh dial: %w", ctx.Err())
			case <-time.After(RealmConnectSleepTimeout):
			}

			continue
		}

		defer client.Close()

		break
	}

	session, err := client.NewSession()
	if err != nil {
		return nil, fmt.Errorf("ssh session: %w", err)
	}

	defer session.Close()

	var b, e bytes.Buffer

	session.Stdout = &b
	session.Stderr = &e

	defer func() {
		switch errstr := e.String(); errstr {
		case "":
			fmt.Fprintf(os.Stderr, "%s: SSH Session StdErr: empty\n", tag)
		default:
			fmt.Fprintf(os.Stderr, "%s: SSH Session StdErr:\n", tag)
			for _, line := range strings.Split(errstr, "\n") {
				fmt.Fprintf(os.Stderr, "%s: | %s\n", tag, line)
			}
		}
	}()

	if err := session.Run(cmd); err != nil {
		fmt.Fprintf(os.Stderr, "%s: ssh run stdout: %s\n", tag, b.String())

		// addbrigade dies with its JSON answer on stdout and a non-zero
		// exit: 507 means no pair with a free slot matched (the PRO
		// networks are full), which the caller tells from a failure.
		if answ := decodeRealmAnswer(b.Bytes()); answ != nil && answ.Code == http.StatusInsufficientStorage {
			return nil, fmt.Errorf("%w: %s", ErrNoFreeSlots, answ.Message)
		}

		return nil, fmt.Errorf("ssh run: %w", err)
	}

	r := bufio.NewReader(httputil.NewChunkedReader(&b))

	payload, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("chunk read: %w", err)
	}

	wgconf := &dcmgmt.Answer{}
	if err := json.Unmarshal(payload, &wgconf); err != nil {
		return nil, fmt.Errorf("json unmarshal: %w", err)
	}

	return wgconf, nil
}

func DefineBrigadeRealm(ctx context.Context, db *pgxpool.Pool, brigadeID uuid.UUID,
) (uuid.UUID, netip.AddrPort, error) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return uuid.Nil, netip.AddrPort{}, fmt.Errorf("begin: %w", err)
	}

	defer tx.Rollback(ctx)

	ok, err := isBrigadeLocated(ctx, tx, brigadeID)
	if err != nil {
		return uuid.Nil, netip.AddrPort{}, fmt.Errorf("check realm: %w", err)
	}

	if ok {
		return uuid.Nil, netip.AddrPort{}, ErrBrigadeAlreadyLocated
	}

	realmID, addr, err := selectBrigadeRealm(ctx, tx, brigadeID)
	if err != nil {
		return uuid.Nil, netip.AddrPort{}, fmt.Errorf("get realm: %w", err)
	}

	if err := storeBrigadierDraftRealm(ctx, tx, brigadeID, realmID); err != nil {
		return uuid.Nil, netip.AddrPort{}, fmt.Errorf("store realm: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return uuid.Nil, netip.AddrPort{}, fmt.Errorf("commit: %w", err)
	}

	return realmID, addr, nil
}

func storeBrigadierDraftRealm(ctx context.Context, tx pgx.Tx,
	brigadeID uuid.UUID, realmID uuid.UUID,
) error {
	sqlStoreRealmRelation := `
	INSERT INTO
		head.brigadier_realms (brigade_id,	realm_id, featured, draft)
	VALUES
		($1, $2, false, true)
	`
	if _, err := tx.Exec(ctx, sqlStoreRealmRelation, brigadeID, realmID); err != nil {
		return fmt.Errorf("insert rel: %w", err)
	}

	sqlCreateRealmAction := `
	INSERT INTO
		head.brigadier_realms_actions (brigade_id, realm_id, event_name, event_info, event_time)
	VALUES
		($1, $2, 'order', 'draft', NOW() AT TIME ZONE 'UTC')
	`
	if _, err := tx.Exec(ctx, sqlCreateRealmAction, brigadeID, realmID); err != nil {
		return fmt.Errorf("insert action: %w", err)
	}

	return nil
}

func promoteBrigadierRealm(ctx context.Context, db *pgxpool.Pool,
	brigadeID uuid.UUID, realmID uuid.UUID,
) error {
	fmt.Fprintf(os.Stderr, "promoteBrigadierRealm: %s %s\n", brigadeID, realmID)

	tx, err := db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}

	defer tx.Rollback(ctx)

	sqlStoreRealmRelation := `
	UPDATE
		head.brigadier_realms
	SET
		draft=false,
		featured=true
	WHERE
		brigade_id=$1
		AND realm_id=$2
	`
	ct, err := tx.Exec(ctx, sqlStoreRealmRelation, brigadeID, realmID)
	if err != nil {
		return fmt.Errorf("update rel: %w", err)
	}

	if ct.RowsAffected() == 0 {
		return fmt.Errorf("update rel: %w", ErrDraftRealmNotFound)
	}

	sqlCreateRealmAction := `
	INSERT INTO
		head.brigadier_realms_actions (brigade_id, realm_id, event_name, event_info, event_time)
	VALUES
		($1, $2, 'modify', 'promote', NOW() AT TIME ZONE 'UTC')
	`
	if _, err := tx.Exec(ctx, sqlCreateRealmAction, brigadeID, realmID); err != nil {
		return fmt.Errorf("insert action: %w", err)
	}

	if err := undeleteBrigadier(ctx, tx, brigadeID); err != nil {
		return fmt.Errorf("undelete: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}

	return nil
}

func undeleteBrigadier(ctx context.Context, tx pgx.Tx, brigadeID uuid.UUID) error {
	sqlUndeleteBrigadier := `
	DELETE FROM
		head.deleted_brigadiers
	WHERE
		brigade_id=$1
	`

	comm, err := tx.Exec(ctx, sqlUndeleteBrigadier, brigadeID)
	if err != nil {
		return fmt.Errorf("delete: %w", err)
	}

	if comm.RowsAffected() == 0 {
		return nil
	}

	event := "restore_brigade"

	sqlCreateRealmAction := `
	INSERT INTO
		head.brigades_actions (brigade_id, event_name, event_info, event_time)
	VALUES
		($1, $2, '', NOW() AT TIME ZONE 'UTC')
	`
	if _, err := tx.Exec(ctx, sqlCreateRealmAction, brigadeID, event); err != nil {
		return fmt.Errorf("insert action: %w", err)
	}

	return nil
}

func isBrigadeLocated(ctx context.Context, tx pgx.Tx, brigadeID uuid.UUID) (bool, error) {
	sqlCheckRealm := `
	SELECT
		COUNT(br.realm_id)
	FROM
		head.brigadier_realms AS br
		JOIN head.realms AS r ON r.realm_id=br.realm_id
	WHERE
		br.brigade_id=$1
		AND br.draft = false
	`

	var n int
	if err := tx.QueryRow(ctx, sqlCheckRealm, brigadeID).Scan(&n); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}

		return false, fmt.Errorf("select: %w", err)
	}

	if n == 0 {
		return false, nil
	}

	return true, nil
}

func selectBrigadeRealm(ctx context.Context, tx pgx.Tx,
	brigadeID uuid.UUID,
) (uuid.UUID, netip.AddrPort, error) {
	// we assume that brigadier_partners has exactly one partner_id per brigade_id
	sqlSelectRealm := `
	SELECT
		r.realm_id, r.control_ip
	FROM
		head.brigadiers AS b					   	-- brigadiers
		JOIN head.brigadier_partners AS bp ON bp.brigade_id=b.brigade_id 	-- brigadier_partners
		JOIN head.partners_realms AS pr ON pr.partner_id = bp.partner_id	-- partners_realms
		JOIN head.realms AS r ON r.realm_id=pr.realm_id		-- realms
		LEFT JOIN head.brigadier_realms AS br ON br.realm_id=pr.realm_id AND br.brigade_id=b.brigade_id	-- brigadier_realms
	WHERE
		b.brigade_id=$1
		AND r.is_active=true
		AND r.open_for_regs=true
		AND r.free_slots>0
		AND br.realm_id IS NULL
	ORDER BY RANDOM() LIMIT 1
	`

	var (
		id uuid.UUID
		ip netip.Addr
	)
	if err := tx.QueryRow(ctx, sqlSelectRealm, brigadeID).Scan(&id, &ip); err != nil {
		return uuid.Nil, netip.AddrPort{}, fmt.Errorf("select: %w", err)
	}

	return id, netip.AddrPortFrom(ip, DefaultRealmsPort), nil
}
