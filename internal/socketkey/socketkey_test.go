package socketkey

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"strings"
	"testing"
)

const sampleJSON = `{
  "config": {"name": "VPN_41_1762460524", "domain": "start.example.org", "version": 1, "extended": 0, "skin": "dbffa4ca"},
  "protocol0": {"id": "31970000-0000-4000-8000-000000000784", "port": 443, "address": "start.example.org",
                "shortId": "d086000000000042d", "publicKey": "A3ugPUBLICKEYPUBLICKEYPUBLICKEYPUBLIC0Bs", "serverName": "www.microsoft.com"},
  "shadowsocks": {"host": "start.example.org", "port": 41999, "cipher": "chacha20-ietf-poly1305",
                  "outline": {"prefix": "%16%03%01%00%C2%A8%01%01"}, "password": "EXnIpassword"},
  "subscription": ["https://sub.example.org/abc"]
}`

func TestDecodeRoundTrip(t *testing.T) {
	tok, err := Encode([]byte(sampleJSON))
	if err != nil {
		t.Fatalf("encode: %s", err)
	}

	for _, c := range tok {
		if !strings.ContainsRune(Alphabet, c) {
			t.Fatalf("token has a non-base58 char %q", c)
		}
	}

	link := "https://s3.amazonaws.com/storage-current/g19n.html?search=" + tok

	k, err := Decode(link)
	if err != nil {
		t.Fatalf("decode: %s", err)
	}

	if k.Name != "VPN_41_1762460524" || k.Version != 1 || k.Skin != "dbffa4ca" || k.Domain != "start.example.org" {
		t.Fatalf("config: %+v", k)
	}

	wantSS := "ss://" + base64.StdEncoding.EncodeToString([]byte("chacha20-ietf-poly1305:EXnIpassword")) +
		"@start.example.org:41999/?outline=1&prefix=%2516%2503%2501%2500%25C2%25A8%2501%2501#VPN_41_1762460524"
	if k.SS != wantSS {
		t.Fatalf("ss:\n got %s\nwant %s", k.SS, wantSS)
	}

	wantVLESS := "vless://31970000-0000-4000-8000-000000000784@start.example.org:443" +
		"?security=reality&encryption=none&headerType=none&fp=chrome&type=tcp&flow=xtls-rprx-vision" +
		"&pbk=A3ugPUBLICKEYPUBLICKEYPUBLICKEYPUBLIC0Bs&sni=www.microsoft.com&sid=d086000000000042d#VPN_41_1762460524"
	if k.VLESS != wantVLESS {
		t.Fatalf("vless:\n got %s\nwant %s", k.VLESS, wantVLESS)
	}

	if k.Subscription != "https://sub.example.org/abc" || k.SSHost != "start.example.org" || k.VLESSHost != "start.example.org" {
		t.Fatalf("subscription/hosts: %+v", k)
	}

	// the bare token and the app form decode the same
	for _, in := range []string{tok, "g19://open?search=" + tok, link + "&x=1"} {
		if k2, err := Decode(in); err != nil || k2.VLESS != k.VLESS {
			t.Fatalf("decode %.40s…: %v", in, err)
		}
	}
}

func TestDecodeZlibAndArrays(t *testing.T) {
	doc := `{"config": {"name": "N", "version": "2"},
	  "protocol0": [null, "x", {"address": "fb.example", "port": "443", "id": "f", "fallback": true},
	                {"address": "p2.example", "port": "443", "id": "b", "priority": 2},
	                {"address": "p1.example", "port": "443", "id": "a", "priority": 1}],
	  "subscription": [12, "http://plain", "https://sub.example/x", "https://second"]}`

	var buf bytes.Buffer

	w := zlib.NewWriter(&buf)
	w.Write([]byte(doc))
	w.Close()

	k, err := Decode(Base58Encode(buf.Bytes()))
	if err != nil {
		t.Fatalf("decode zlib: %s", err)
	}

	if k.Version != 2 || k.VLESSHost != "p1.example" || !strings.HasPrefix(k.VLESS, "vless://a@p1.example:443?") {
		t.Fatalf("array pick: %+v", k)
	}

	if k.SS != "" || k.Subscription != "https://sub.example/x" {
		t.Fatalf("ss/subscription: %+v", k)
	}
}

func TestTokenErrors(t *testing.T) {
	if _, err := Token("https://x/g19n.html"); err == nil {
		t.Fatal("link without search must fail")
	}

	if _, err := Token("https://x/g19n.html?search=abc0"); err == nil {
		t.Fatal("0 is not base58")
	}

	if _, err := Decode(Base58Encode([]byte("not compressed"))); err == nil {
		t.Fatal("garbage must fail")
	}

	if _, err := Decode(""); err == nil {
		t.Fatal("empty must fail")
	}
}

func TestBase58(t *testing.T) {
	for _, b := range [][]byte{{}, {0}, {0, 0, 1}, {1, 2, 3, 255}, bytes.Repeat([]byte{0x1f, 0x8b, 7}, 50)} {
		got, err := Base58Decode(Base58Encode(b))
		if err != nil || !bytes.Equal(got, b) {
			t.Fatalf("round trip %v: %v %v", b, got, err)
		}
	}

	if Base58Encode([]byte{0, 0, 0xff}) != "115Q" {
		t.Fatalf("known vector: %s", Base58Encode([]byte{0, 0, 0xff}))
	}
}

func TestEncodeURIComponent(t *testing.T) {
	if got := encodeURIComponent("VPN 41/ü-_.!~*'()"); got != "VPN%2041%2F%C3%BC-_.!~*'()" {
		t.Fatalf("encodeURIComponent: %s", got)
	}
}
