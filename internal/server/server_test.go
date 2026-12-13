package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"beacon/internal/check"
	"beacon/internal/config"
)

func setup(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	dir := t.TempDir()
	store, err := config.Open(filepath.Join(dir, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := SetPassword(dir, "correct-horse"); err != nil {
		t.Fatal(err)
	}
	auth, err := NewAuth(dir)
	if err != nil {
		t.Fatal(err)
	}
	mon := check.NewMonitor(nil)
	cfg, _, _ := store.Snapshot()
	mon.Apply(cfg)
	s := &Server{Store: store, Monitor: mon, Auth: auth, Icons: NewIcons(dir), Static: fstest.MapFS{"index.html": {Data: []byte("hi")}}, Version: "test"}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return ts, dir
}

func do(t *testing.T, c *http.Client, method, url, body string, csrf bool) (*http.Response, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	if csrf {
		req.Header.Set("X-Beacon", "1")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var m map[string]any
	json.Unmarshal(b, &m)
	return resp, m
}

func TestAdminFlow(t *testing.T) {
	ts, _ := setup(t)
	j, _ := cookiejar.New(nil)
	c := &http.Client{Jar: j}

	if r, _ := do(t, c, "GET", ts.URL+"/api/admin/config", "", false); r.StatusCode != 401 {
		t.Fatalf("admin without login: %d", r.StatusCode)
	}
	if r, _ := do(t, c, "POST", ts.URL+"/api/login", `{"password":"correct-horse"}`, false); r.StatusCode != 403 {
		t.Fatalf("login without CSRF header should be refused: %d", r.StatusCode)
	}
	if r, _ := do(t, c, "POST", ts.URL+"/api/login", `{"password":"nope"}`, true); r.StatusCode != 401 {
		t.Fatalf("bad password: %d", r.StatusCode)
	}
	if r, _ := do(t, c, "POST", ts.URL+"/api/login", `{"password":"correct-horse"}`, true); r.StatusCode != 200 {
		t.Fatalf("login: %d", r.StatusCode)
	}

	r, got := do(t, c, "GET", ts.URL+"/api/admin/config", "", false)
	if r.StatusCode != 200 {
		t.Fatalf("admin config: %d", r.StatusCode)
	}
	version := got["version"].(string)
	cfg := got["config"].(map[string]any)
	cfg["title"] = "Changed"
	body, _ := json.Marshal(map[string]any{"version": version, "config": cfg})

	if r, _ := do(t, c, "PUT", ts.URL+"/api/admin/config", string(body), true); r.StatusCode != 200 {
		t.Fatalf("put: %d", r.StatusCode)
	}
	// Same stale version again must conflict.
	if r, _ := do(t, c, "PUT", ts.URL+"/api/admin/config", string(body), true); r.StatusCode != 409 {
		t.Fatalf("stale put should conflict: %d", r.StatusCode)
	}
	_, page := do(t, c, "GET", ts.URL+"/api/page", "", false)
	if page["title"] != "Changed" {
		t.Fatalf("page title = %v", page["title"])
	}

	// Invalid config returns the problem list.
	cfg["theme"] = "neon"
	_, cur := do(t, c, "GET", ts.URL+"/api/admin/config", "", false)
	body, _ = json.Marshal(map[string]any{"version": cur["version"], "config": cfg})
	r, res := do(t, c, "PUT", ts.URL+"/api/admin/config", string(body), true)
	if r.StatusCode != 422 || res["problems"] == nil {
		t.Fatalf("invalid: %d %v", r.StatusCode, res)
	}
}

func TestPageHidesNothingSensitive(t *testing.T) {
	ts, _ := setup(t)
	resp, err := http.Get(ts.URL + "/api/page")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(b), "password") && strings.Contains(string(b), "$2a$") {
		t.Fatal("password hash leaked")
	}
	if resp.Header.Get("Content-Security-Policy") == "" {
		t.Fatal("missing CSP")
	}
}

func TestLoginLockout(t *testing.T) {
	ts, _ := setup(t)
	c := &http.Client{}
	var last *http.Response
	var body map[string]any
	for i := 0; i < 6; i++ {
		last, body = do(t, c, "POST", ts.URL+"/api/login", `{"password":"wrong"}`, true)
	}
	if last.StatusCode != 401 || !strings.Contains(body["error"].(string), "too many") {
		t.Fatalf("expected lockout, got %d %v", last.StatusCode, body)
	}
}

func TestIconKind(t *testing.T) {
	for in, want := range map[string]string{"": "image", "proxmox": "image", "home-assistant.png": "image", "https://x/y.png": "image", "file:a.png": "image", "🎬": "text", "Plex TV": "text"} {
		if got := IconKind(in); got != want {
			t.Errorf("IconKind(%q) = %s, want %s", in, got, want)
		}
	}
}
