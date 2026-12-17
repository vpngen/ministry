package procards

import (
	"errors"
	"strings"
	"testing"
)

func TestParseCSVProviderExport(t *testing.T) {
	in := "\xef\xbb\xbfid,url,claimed_at,order_ref,status,funding_status\n" +
		"\"0022adb6-859c-4fd2-b4c0-b7f6fa27dcd6\",\"https://t.me/DevCardBot3?start=g_aaa\",\"\",\"\",\"\",\"\"\n" +
		"\"024e2482-27a1-4dd5-a0ef-4d39175e8494\",\"https://t.me/DevCardBot3?start=g_bbb\",\"\",\"\",\"\",\"\"\n" +
		"\"dup\",\"https://t.me/DevCardBot3?start=g_aaa\",\"\",\"\",\"\",\"\"\n" +
		"\"empty\",\"\",\"\",\"\",\"\",\"\"\n"

	rows, err := ParseCSV(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}

	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2: %+v", len(rows), rows)
	}

	if rows[0].GiftID != "0022adb6-859c-4fd2-b4c0-b7f6fa27dcd6" || rows[0].Link != "https://t.me/DevCardBot3?start=g_aaa" {
		t.Fatalf("row 0 = %+v", rows[0])
	}

	if rows[1].GiftID != "024e2482-27a1-4dd5-a0ef-4d39175e8494" {
		t.Fatalf("row 1 = %+v", rows[1])
	}
}

func TestParseCSVNoHeader(t *testing.T) {
	rows, err := ParseCSV(strings.NewReader("https://t.me/x?start=1\nhttps://t.me/x?start=2\n\n"))
	if err != nil {
		t.Fatal(err)
	}

	if len(rows) != 2 || rows[0].GiftID != "" || rows[1].Link != "https://t.me/x?start=2" {
		t.Fatalf("rows = %+v", rows)
	}
}

func TestParseCSVRejects(t *testing.T) {
	for _, in := range []string{"", "id,status\n1,ok\n", "id,url\n1,not-a-link\n"} {
		if _, err := ParseCSV(strings.NewReader(in)); !errors.Is(err, ErrBadCSV) {
			t.Fatalf("%q: err = %v, want ErrBadCSV", in, err)
		}
	}
}

func TestCardStatus(t *testing.T) {
	c := Card{Active: true}
	if c.Status() != "free" {
		t.Fatal(c.Status())
	}

	c.Active = false
	if c.Status() != "disabled" {
		t.Fatal(c.Status())
	}

	c.BrigadeID.Valid = true
	if c.Status() != "given" {
		t.Fatal(c.Status())
	}
}
