// Package socketkey decodes the partner's socket-key page link (good_content
// of the vip.vpn.works goods list) into the VLESS, Shadowsocks and subscription
// links the key page itself builds in the browser (PRO_STATE_TRIAL.md 7,
// "good_content decoded"): link = <page>?search=<token>, token = base58
// (Bitcoin alphabet) of gzip (pako.inflate also takes zlib) of a JSON document
// {config, protocol0, shadowsocks, subscription}. The links are assembled byte
// for byte like the page does (the stored Outline prefix is percent-encoded
// twice on purpose), so what we hand out equals what the page would copy.
package socketkey

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"sort"
	"strings"
)

const (
	// Alphabet is the Bitcoin base58 alphabet used by the key page.
	Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

	// SupportedVersion is the config.version this decoder was written for;
	// a different version is decoded on a best-effort basis and flagged.
	SupportedVersion = 1

	maxPayload = 64 << 10 // decompressed JSON cap
	searchKey  = "search="
)

var (
	ErrNoToken        = errors.New("no search token in the link")
	ErrBadToken       = errors.New("token is not base58")
	ErrBadPayload     = errors.New("token payload is not the expected JSON")
	ErrPayloadTooLong = errors.New("token payload too long")
)

// Key is what the page would show for one good.
type Key struct {
	Name    string // config.name, the label (#fragment) of every link
	Domain  string // config.domain
	Skin    string // config.skin
	Version int    // config.version (SupportedVersion when the decoder matches it)

	VLESS        string // vless://... (empty when the payload has no usable protocol0)
	SS           string // ss://... (empty when the payload has no shadowsocks)
	Subscription string // first https:// entry of subscription (Hiddify / Rabbit Hole import)

	VLESSHost string // protocol0.address
	SSHost    string // shadowsocks.host
}

// flexString accepts a JSON string or number (ports come as numbers today).
type flexString string

func (f *flexString) UnmarshalJSON(b []byte) error {
	if len(b) == 0 || string(b) == "null" {
		*f = ""

		return nil
	}

	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}

		*f = flexString(s)

		return nil
	}

	*f = flexString(strings.TrimSpace(string(b)))

	return nil
}

type protocol0 struct {
	ID         string     `json:"id"`
	Port       flexString `json:"port"`
	Address    string     `json:"address"`
	ShortID    string     `json:"shortId"`
	PublicKey  string     `json:"publicKey"`
	ServerName string     `json:"serverName"`
	Priority   int        `json:"priority"`
	Fallback   bool       `json:"fallback"`
}

type payload struct {
	Config struct {
		Name     string     `json:"name"`
		Domain   string     `json:"domain"`
		Version  flexString `json:"version"`
		Extended flexString `json:"extended"`
		Skin     string     `json:"skin"`
	} `json:"config"`
	Protocol0   json.RawMessage `json:"protocol0"`
	Shadowsocks *struct {
		Host     string     `json:"host"`
		Port     flexString `json:"port"`
		Cipher   string     `json:"cipher"`
		Password string     `json:"password"`
		Outline  *struct {
			Prefix string `json:"prefix"`
		} `json:"outline"`
	} `json:"shadowsocks"`
	Subscription json.RawMessage `json:"subscription"`
}

// Token returns the search token of a key page link. It accepts the full
// link (…?search=<token> or …/search=<token>) and a bare token.
func Token(link string) (string, error) {
	s := strings.TrimSpace(link)

	if i := strings.LastIndex(s, searchKey); i >= 0 {
		s = s[i+len(searchKey):]
		if j := strings.IndexAny(s, "&#"); j >= 0 {
			s = s[:j]
		}
	} else if strings.ContainsAny(s, ":/?=") {
		return "", ErrNoToken
	}

	if s == "" {
		return "", ErrNoToken
	}

	for _, c := range s {
		if !strings.ContainsRune(Alphabet, c) {
			return "", fmt.Errorf("%w: %q", ErrBadToken, c)
		}
	}

	return s, nil
}

// Base58Decode decodes a Bitcoin-alphabet base58 string (leading '1' = 0x00).
func Base58Decode(s string) ([]byte, error) {
	n := new(big.Int)
	radix := big.NewInt(58)

	for _, c := range s {
		i := strings.IndexRune(Alphabet, c)
		if i < 0 {
			return nil, fmt.Errorf("%w: %q", ErrBadToken, c)
		}

		n.Mul(n, radix)
		n.Add(n, big.NewInt(int64(i)))
	}

	zeros := len(s) - len(strings.TrimLeft(s, string(Alphabet[0])))
	out := make([]byte, zeros, zeros+len(s))

	if n.Sign() > 0 {
		out = append(out, n.Bytes()...)
	}

	return out, nil
}

// Base58Encode is the inverse of Base58Decode (tests and tooling).
func Base58Encode(b []byte) string {
	n := new(big.Int).SetBytes(b)
	radix := big.NewInt(58)
	mod := new(big.Int)

	var out []byte

	for n.Sign() > 0 {
		n.DivMod(n, radix, mod)
		out = append(out, Alphabet[mod.Int64()])
	}

	for _, c := range b {
		if c != 0 {
			break
		}

		out = append(out, Alphabet[0])
	}

	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}

	return string(out)
}

func inflate(raw []byte) ([]byte, error) {
	var (
		r   io.ReadCloser
		err error
	)

	if len(raw) >= 2 && raw[0] == 0x1f && raw[1] == 0x8b {
		r, err = gzip.NewReader(bytes.NewReader(raw))
	} else {
		r, err = zlib.NewReader(bytes.NewReader(raw))
	}

	if err != nil {
		return nil, fmt.Errorf("%w: inflate: %w", ErrBadPayload, err)
	}
	defer r.Close()

	out, err := io.ReadAll(io.LimitReader(r, maxPayload+1))
	if err != nil {
		return nil, fmt.Errorf("%w: inflate: %w", ErrBadPayload, err)
	}

	if len(out) > maxPayload {
		return nil, ErrPayloadTooLong
	}

	return out, nil
}

// Decode turns a key page link (or bare token) into the links of the key.
func Decode(link string) (*Key, error) {
	tok, err := Token(link)
	if err != nil {
		return nil, err
	}

	raw, err := Base58Decode(tok)
	if err != nil {
		return nil, err
	}

	doc, err := inflate(raw)
	if err != nil {
		return nil, err
	}

	return DecodeJSON(doc)
}

// DecodeJSON builds the key from the inflated JSON document.
func DecodeJSON(doc []byte) (*Key, error) {
	var p payload
	if err := json.Unmarshal(doc, &p); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBadPayload, err)
	}

	if p.Config.Name == "" && p.Shadowsocks == nil && len(p.Protocol0) == 0 {
		return nil, fmt.Errorf("%w: no config, protocol0 or shadowsocks", ErrBadPayload)
	}

	k := &Key{
		Name:   p.Config.Name,
		Domain: p.Config.Domain,
		Skin:   p.Config.Skin,
	}

	fmt.Sscanf(string(p.Config.Version), "%d", &k.Version)

	label := encodeURIComponent(p.Config.Name)

	if ss := p.Shadowsocks; ss != nil && ss.Host != "" {
		userinfo := base64.StdEncoding.EncodeToString([]byte(ss.Cipher + ":" + ss.Password))
		k.SS = "ss://" + userinfo + "@" + ss.Host + ":" + string(ss.Port)

		if ss.Outline != nil && ss.Outline.Prefix != "" {
			k.SS += "/?outline=1&prefix=" + encodeURIComponent(ss.Outline.Prefix)
		}

		k.SS += "#" + label
		k.SSHost = ss.Host
	}

	if p0 := pickProtocol0(p.Protocol0); p0 != nil && p0.Address != "" {
		k.VLESS = "vless://" + p0.ID + "@" + p0.Address + ":" + string(p0.Port) +
			"?security=reality&encryption=none&headerType=none&fp=chrome&type=tcp&flow=xtls-rprx-vision" +
			"&pbk=" + p0.PublicKey + "&sni=" + p0.ServerName + "&sid=" + p0.ShortID + "#" + label
		k.VLESSHost = p0.Address
	}

	k.Subscription = pickSubscription(p.Subscription)

	return k, nil
}

// pickProtocol0 mirrors the page: an object is taken as is; an array is
// filtered to objects without fallback and the lowest priority wins.
func pickProtocol0(raw json.RawMessage) *protocol0 {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}

	if raw[0] == '{' {
		var p protocol0
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil
		}

		return &p
	}

	if raw[0] != '[' {
		return nil
	}

	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil
	}

	var list []protocol0

	for _, it := range items {
		it = bytes.TrimSpace(it)
		if len(it) == 0 || it[0] != '{' {
			continue
		}

		var p protocol0
		if err := json.Unmarshal(it, &p); err != nil || p.Fallback {
			continue
		}

		list = append(list, p)
	}

	if len(list) == 0 {
		return nil
	}

	sort.SliceStable(list, func(i, j int) bool { return list[i].Priority < list[j].Priority })

	return &list[0]
}

func pickSubscription(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '[' {
		return ""
	}

	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return ""
	}

	for _, it := range items {
		var s string
		if err := json.Unmarshal(it, &s); err == nil && strings.HasPrefix(s, "https://") {
			return s
		}
	}

	return ""
}

// encodeURIComponent matches the JavaScript function: everything but
// A-Z a-z 0-9 - _ . ! ~ * ' ( ) is percent-encoded as UTF-8 bytes.
func encodeURIComponent(s string) string {
	const hexdigits = "0123456789ABCDEF"

	var b strings.Builder

	for i := 0; i < len(s); i++ {
		c := s[i]

		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			b.WriteByte(c)
		case strings.IndexByte("-_.!~*'()", c) >= 0:
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hexdigits[c>>4])
			b.WriteByte(hexdigits[c&0x0f])
		}
	}

	return b.String()
}

// Encode builds a token from a JSON document (gzip + base58); the inverse
// of Decode for tests and local tooling.
func Encode(doc []byte) (string, error) {
	var buf bytes.Buffer

	w := gzip.NewWriter(&buf)
	if _, err := w.Write(doc); err != nil {
		return "", err
	}

	if err := w.Close(); err != nil {
		return "", err
	}

	return Base58Encode(buf.Bytes()), nil
}
