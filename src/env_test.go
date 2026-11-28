package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
)

func TestParseDotenv(t *testing.T) {
	in := "# c\nexport A=\"x\\ny\"\nB='q # r'\nC=plain # note\nD=\"esc \\\\n kept\"\nA=second\nbad line\n"
	got := parseDotenv(in)
	want := []kv{{"A", "x\ny"}, {"B", "q # r"}, {"C", "plain"}, {"D", `esc \n kept`}, {"A", "second"}}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%d: got %q want %q", i, got[i], want[i])
		}
	}
}

func TestRewriteDBURL(t *testing.T) {
	v, ok := rewriteDBURL("postgresql://u:p@127.0.0.1:6432/site_x?pgbouncer=true&connection_limit=10", "r", "pw", "site_x")
	if !ok || v != "postgresql://r:pw@asam-pg:5432/site_x?connection_limit=10" {
		t.Fatalf("got %q %v", v, ok)
	}
	if v, ok := rewriteDBURL("postgresql://u:p@db.example.com/x", "r", "pw", "d"); ok || v != "postgresql://u:p@db.example.com/x" {
		t.Fatalf("external url changed: %q", v)
	}
	if _, ok := rewriteDBURL("https://127.0.0.1:3191", "r", "pw", "d"); ok {
		t.Fatal("non-postgres url rewritten")
	}
}

func TestFormatRoundTrip(t *testing.T) {
	id, _ := age.GenerateX25519Identity()
	keyAge, err := sealIdentity(id, "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unlockIdentity(keyAge, "wrong password here"); err != errWrongPassword {
		t.Fatalf("wrong password: %v", err)
	}
	got, err := unlockIdentity(keyAge, "correct horse battery")
	if err != nil || got.String() != id.String() {
		t.Fatalf("unlock: %v", err)
	}
	var buf bytes.Buffer
	buf.WriteString(magic)
	writeBlock(&buf, []byte(`{"format":1,"site":"x"}`))
	writeBlock(&buf, keyAge)
	w, _ := age.Encrypt(&buf, id.Recipient())
	w.Write([]byte("payload"))
	w.Close()
	r := bufio.NewReader(&buf)
	r.Discard(len(magic))
	if b, _ := readBlock(r, 1<<20); string(b) != `{"format":1,"site":"x"}` {
		t.Fatalf("manifest %q", b)
	}
	readBlock(r, 1<<16)
	dr, err := age.Decrypt(r, got)
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := io.ReadAll(dr); string(p) != "payload" {
		t.Fatalf("payload %q", p)
	}
}

func TestValidSite(t *testing.T) {
	for s, ok := range map[string]bool{"my-site": true, "a1": true, "": false, "-x": false, "../x": false, "A": false} {
		if validSite(s) != ok {
			t.Errorf("%q", s)
		}
	}
}

func TestDescribeKavenegar(t *testing.T) {
	to, text, _ := describe("api.kavenegar.com", "/v1/KEY/verify/lookup.json", map[string]string{"receptor": "09120000000", "token": "4821", "template": "login"})
	if to != "09120000000" || text != "4821  (template login)" {
		t.Fatalf("got %q %q", to, text)
	}
	r := fakeReply("api.kavenegar.com", "/v1/KEY/verify/lookup.json", map[string]string{"receptor": "0912"}).(map[string]any)
	if r["return"].(map[string]any)["status"] != 200 {
		t.Fatal("kavenegar reply must say status 200")
	}
}

func TestDescribeTelegramReply(t *testing.T) {
	to, text, links := describe("api.telegram.org", "", map[string]string{"chat_id": "42", "text": "login",
		"reply_markup": `{"inline_keyboard":[[{"text":"open","url":"https://example.com/api/auth/link?t=abc"}]]}`})
	if to != "42" || text != "login" || len(links) != 1 || links[0] != "https://example.com/api/auth/link?t=abc" {
		t.Fatalf("got %q %q %v", to, text, links)
	}
	if e := botEntities("/start login"); len(e) != 1 || e[0].(map[string]any)["length"] != 6 {
		t.Fatalf("entities %v", e)
	}
}

// a backup split into .001/.002/.003 reads as one file; a missing middle part is named
func TestSplitBackup(t *testing.T) {
	id, _ := age.GenerateX25519Identity()
	keyAge, _ := sealIdentity(id, "correct horse battery")
	var buf bytes.Buffer
	buf.WriteString(magic)
	writeBlock(&buf, []byte(`{"format":1,"site":"x","day":"2026-11-28"}`))
	writeBlock(&buf, keyAge)
	w, _ := age.Encrypt(&buf, id.Recipient())
	w.Write(bytes.Repeat([]byte("payload "), 50000))
	w.Close()
	all := buf.Bytes()
	dir := t.TempDir()
	base := filepath.Join(dir, "x-2026-11-28.asamirror")
	n := len(all) / 3
	for i, part := range [][]byte{all[:n], all[n : 2*n], all[2*n:]} {
		os.WriteFile(fmt.Sprintf("%s.%03d", base, i+1), part, 0o600)
	}
	m, _, r, c, err := openBackup(base + ".001")
	if err != nil {
		t.Fatal(err)
	}
	if m.Site != "x" {
		t.Fatalf("site %q", m.Site)
	}
	dr, err := age.Decrypt(r, id)
	if err != nil {
		t.Fatal(err)
	}
	if p, err := io.ReadAll(dr); err != nil || len(p) != 400000 {
		t.Fatalf("payload %d %v", len(p), err)
	}
	c.Close()
	// last part missing: age notices the stream was cut
	os.Rename(base+".003", base+".x")
	_, _, r, c, _ = openBackup(base + ".001")
	dr, _ = age.Decrypt(r, id)
	if _, err := io.ReadAll(dr); err == nil {
		t.Fatal("truncated set read without error")
	}
	c.Close()
	// middle part missing: named before anything is read
	os.Rename(base+".x", base+".003")
	os.Rename(base+".002", base+".y")
	if _, _, _, _, err := openBackup(base + ".001"); err == nil || !strings.Contains(err.Error(), "part 002 is missing") {
		t.Fatalf("missing part: %v", err)
	}
}
