package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStarterIsValid(t *testing.T) {
	c, err := Parse([]byte(Starter))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Items()) == 0 || c.Items()[0].ID == "" {
		t.Fatal("starter should have items with IDs")
	}
}

func TestValidateReportsEveryProblem(t *testing.T) {
	_, err := Parse([]byte(`
title: x
theme: neon
groups:
  - name: A
    items:
      - name: ""
        url: javascript:alert(1)
      - name: B
        url: http://b
        check: { ip: not-an-ip, tcp: ["x:"], expect_status: [999] }
`))
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("want ValidationError, got %v", err)
	}
	for _, want := range []string{"theme", "name is required", "not allowed", "not an IP", "tcp", "expect_status"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in:\n%v", want, err)
		}
	}
}

func TestUnknownFieldRejected(t *testing.T) {
	_, err := Parse([]byte("title: x\ngroups:\n  - name: A\n    items:\n      - name: B\n        url: http://b\n        chek: {}\n"))
	if err == nil || !strings.Contains(err.Error(), "chek") {
		t.Fatalf("typo should be rejected, got %v", err)
	}
}

func TestIDsAreUniqueAndStable(t *testing.T) {
	c, err := Parse([]byte("groups:\n  - name: A\n    items:\n      - {name: Plex, url: http://a}\n      - {name: Plex, url: http://b}\n      - {id: plex-2, name: Other, url: http://c}\n"))
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, it := range c.Items() {
		ids = append(ids, it.ID)
	}
	if got := strings.Join(ids, ","); got != "plex,plex-3,plex-2" {
		t.Fatalf("ids = %s", got)
	}
}

func TestDurationRoundTrip(t *testing.T) {
	c, err := Parse([]byte("checks: {interval: 90s, timeout: 3}\ngroups: []\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Interval().Seconds() != 90 || c.Timeout().Seconds() != 3 {
		t.Fatalf("got %v %v", c.Interval(), c.Timeout())
	}
	out, _ := Marshal(c)
	if !strings.Contains(string(out), "interval: 1m30s") {
		t.Fatalf("marshal:\n%s", out)
	}
}

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestStoreConflictHistoryRollback(t *testing.T) {
	s := newStore(t)
	_, _, v0 := s.Snapshot()

	v1, err := s.Update(v0, func(c *Config) error { c.Title = "one"; return nil })
	if err != nil {
		t.Fatal(err)
	}
	// A second writer holding the old version must be refused.
	if _, err := s.Update(v0, func(c *Config) error { c.Title = "stale"; return nil }); !errors.Is(err, ErrConflict) {
		t.Fatalf("want conflict, got %v", err)
	}
	// Unpinned (CLI) updates retry against the latest.
	if _, err := s.Update("", func(c *Config) error { c.Title = "two"; return nil }); err != nil {
		t.Fatal(err)
	}
	cfg, _, _ := s.Snapshot()
	if cfg.Title != "two" {
		t.Fatalf("title = %q", cfg.Title)
	}

	h, err := s.History()
	if err != nil || len(h) != 2 {
		t.Fatalf("history = %v, %v", h, err)
	}
	if h[0].Version != v1 {
		t.Fatalf("newest backup should be version %s, got %s", v1, h[0].Version)
	}
	if _, err := s.Rollback(h[0].Name); err != nil {
		t.Fatal(err)
	}
	cfg, _, _ = s.Snapshot()
	if cfg.Title != "one" {
		t.Fatalf("after rollback title = %q", cfg.Title)
	}
	if h2, _ := s.History(); len(h2) != 3 {
		t.Fatalf("rollback should back up the current file too; history len %d", len(h2))
	}
}

func TestInvalidWriteKeepsFile(t *testing.T) {
	s := newStore(t)
	_, before, v := s.Snapshot()
	if _, err := s.Write([]byte("groups: [ {name: }"), v); err == nil {
		t.Fatal("invalid yaml accepted")
	}
	after, _ := os.ReadFile(s.Path())
	if string(after) != string(before) {
		t.Fatal("file changed after a rejected write")
	}
}

func TestRawWritePreservesComments(t *testing.T) {
	s := newStore(t)
	_, _, v := s.Snapshot()
	raw := "# keep me\ntitle: hi # inline\ngroups: []\n"
	if _, err := s.Write([]byte(raw), v); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(s.Path())
	if string(got) != raw {
		t.Fatalf("raw write altered the file:\n%s", got)
	}
}

func TestUpdateRefusesBrokenFileOnDisk(t *testing.T) {
	s := newStore(t)
	os.WriteFile(s.Path(), []byte("groups: [oops"), 0o644)
	if _, err := s.Update("", func(c *Config) error { return nil }); err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("want refusal, got %v", err)
	}
	got, _ := os.ReadFile(s.Path())
	if string(got) != "groups: [oops" {
		t.Fatal("broken hand edit was overwritten")
	}
}

func TestBackupNameTraversal(t *testing.T) {
	s := newStore(t)
	if _, err := s.ReadBackup("../config.yaml"); err == nil {
		t.Fatal("path traversal allowed")
	}
}

func TestEmojiWrittenLiterally(t *testing.T) {
	c, err := Parse([]byte("groups:\n  - name: A\n    items:\n      - {name: X, url: \"http://x\", icon: \"🎬\", description: 'a\\U0001F3AC'}\n"))
	if err != nil {
		t.Fatal(err)
	}
	out, _ := Marshal(c)
	if !strings.Contains(string(out), "🎬") || strings.Contains(string(out), `"\U0001F3AC"`) {
		t.Fatalf("emoji escaped:\n%s", out)
	}
	back, err := Parse(out)
	if err != nil || back.Items()[0].Icon != "🎬" || back.Items()[0].Description != `a\U0001F3AC` {
		t.Fatalf("round trip: %v %+v", err, back.Items()[0])
	}
}
