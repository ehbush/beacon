// Package server is beacon's HTTP API and static file server.
package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"beacon/internal/check"
	"beacon/internal/config"
)

type Server struct {
	Store   *config.Store
	Monitor *check.Monitor
	Auth    *Auth
	Icons   *Icons
	Static  fs.FS
	Version string
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok\n") })
	mux.HandleFunc("GET /metrics", s.metrics)

	mux.HandleFunc("GET /api/page", s.page)
	mux.HandleFunc("GET /api/status", s.status)
	mux.HandleFunc("POST /api/check/{id}", s.checkNow)
	mux.HandleFunc("GET /api/service/{id}", s.serviceDetail)
	mux.HandleFunc("GET /api/service/{id}/probe/{key}", s.probeDetail)
	mux.HandleFunc("GET /icons/{id}", s.icon)

	mux.HandleFunc("POST /api/login", s.login)
	mux.HandleFunc("POST /api/logout", func(w http.ResponseWriter, r *http.Request) {
		s.Auth.Logout(w, r)
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	mux.HandleFunc("GET /api/admin/config", s.admin(s.getConfig))
	mux.HandleFunc("PUT /api/admin/config", s.admin(s.putConfig))
	mux.HandleFunc("GET /api/admin/raw", s.admin(s.getRaw))
	mux.HandleFunc("PUT /api/admin/raw", s.admin(s.putRaw))
	mux.HandleFunc("POST /api/admin/validate", s.admin(s.validate))
	mux.HandleFunc("GET /api/admin/history", s.admin(s.history))
	mux.HandleFunc("GET /api/admin/history/{name}", s.admin(s.historyFile))
	mux.HandleFunc("POST /api/admin/rollback", s.admin(s.rollback))
	mux.HandleFunc("POST /api/admin/notify-test", s.admin(s.notifyTest))
	mux.HandleFunc("POST /api/admin/icons", s.admin(s.uploadIcon))
	mux.HandleFunc("GET /api/admin/icon-preview", s.admin(s.iconPreview))

	static := http.FileServerFS(s.Static)
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" || r.URL.Path == "/index.html" {
			w.Header().Set("Cache-Control", "no-cache")
		}
		if r.URL.Path == "/sw.js" {
			w.Header().Set("Cache-Control", "no-cache")
		}
		static.ServeHTTP(w, r)
	})

	return s.middleware(mux)
}

func (s *Server) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		if !strings.HasPrefix(r.URL.Path, "/icons/") {
			h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data: https:; style-src 'self' 'unsafe-inline'; script-src 'self'; connect-src 'self'; frame-ancestors 'none'")
		}
		// CSRF: state-changing API calls must carry a custom header, which a
		// cross-site form or image cannot set without a CORS preflight that
		// this server never grants.
		if strings.HasPrefix(r.URL.Path, "/api/") && r.Method != http.MethodGet && r.Header.Get("X-Beacon") != "1" {
			writeErr(w, http.StatusForbidden, errors.New("missing X-Beacon header"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) admin(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.Auth.Enabled() {
			writeErr(w, http.StatusForbidden, errors.New("admin is disabled: run `beacon passwd` or set BEACON_ADMIN_PASSWORD"))
			return
		}
		if s.Auth.User(r) == "" {
			writeErr(w, http.StatusUnauthorized, errors.New("sign in required"))
			return
		}
		h(w, r)
	}
}

// --- public ----------------------------------------------------------------

type pageItem struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	URL         string `json:"url"`
	AltURL      string `json:"alt_url,omitempty"` // the other one of url/external_url
	Description string `json:"description,omitempty"`
	IconKind    string `json:"icon_kind"`
	Icon        string `json:"icon"` // text for kind=text, image URL for kind=image
	Monitored   bool   `json:"monitored"`
}

type pageGroup struct {
	Name      string     `json:"name"`
	Collapsed bool       `json:"collapsed"`
	Items     []pageItem `json:"items"`
}

func (s *Server) isInternal(cfg *config.Config, r *http.Request) bool {
	addr := s.Auth.ClientAddr(r)
	if !addr.IsValid() {
		return true
	}
	if addr.IsLoopback() {
		return true
	}
	cidrs := cfg.Network.InternalCIDRs
	if len(cidrs) == 0 {
		return addr.IsPrivate() || addr.IsLinkLocalUnicast()
	}
	for _, c := range cidrs {
		if p, err := netip.ParsePrefix(c); err == nil && p.Contains(addr) {
			return true
		}
	}
	return false
}

func (s *Server) page(w http.ResponseWriter, r *http.Request) {
	cfg, _, version := s.Store.Snapshot()
	internal := s.isInternal(cfg, r)
	var groups []pageGroup
	for _, g := range cfg.Groups {
		pg := pageGroup{Name: g.Name, Collapsed: g.Collapsed, Items: []pageItem{}}
		for _, it := range g.Items {
			pi := pageItem{ID: it.ID, Name: it.Name, URL: it.URL, Description: it.Description, Monitored: it.Check != nil}
			if it.ExternalURL != "" {
				if internal {
					pi.AltURL = it.ExternalURL
				} else {
					pi.URL, pi.AltURL = it.ExternalURL, it.URL
				}
			}
			pi.IconKind = IconKind(it.Icon)
			if pi.IconKind == "image" {
				sum := sha256.Sum256([]byte(it.Icon + "|" + it.URL))
				pi.Icon = "/icons/" + it.ID + "?v=" + hex.EncodeToString(sum[:4])
			} else {
				pi.Icon = it.Icon
			}
			pg.Items = append(pg.Items, pi)
		}
		groups = append(groups, pg)
	}
	engine := cfg.Search.Engine
	if engine == "" {
		engine = config.DefaultEngine
	}
	user := s.Auth.User(r)
	writeJSON(w, 200, map[string]any{
		"version":    version,
		"title":      cfg.Title,
		"subtitle":   cfg.Subtitle,
		"theme":      cfg.Theme,
		"accent":     cfg.Accent,
		"background": cfg.Background,
		"search":     map[string]any{"engine": engine, "bangs": cfg.Search.Bangs},
		"internal":   internal,
		"groups":     groups,
		"admin": map[string]any{
			"enabled":  s.Auth.Enabled(),
			"password": s.Auth.PasswordEnabled(),
			"user":     user,
		},
		"app_version": s.Version,
	})
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	_, _, version := s.Store.Snapshot()
	writeJSON(w, 200, map[string]any{
		"version":  version,
		"now":      time.Now().UTC(),
		"services": s.Monitor.All(),
	})
}

func (s *Server) checkNow(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	st, ok := s.Monitor.CheckNow(ctx, r.PathValue("id"))
	if !ok {
		writeErr(w, 404, errors.New("no such monitored service"))
		return
	}
	writeJSON(w, 200, st)
}

func (s *Server) serviceDetail(w http.ResponseWriter, r *http.Request) {
	d, err := s.Monitor.Detail(r.PathValue("id"))
	if err != nil {
		writeErr(w, 404, err)
		return
	}
	writeJSON(w, 200, d)
}

func (s *Server) probeDetail(w http.ResponseWriter, r *http.Request) {
	d, err := s.Monitor.ProbeDetail(r.PathValue("id"), r.PathValue("key"))
	if err != nil {
		writeErr(w, 404, err)
		return
	}
	writeJSON(w, 200, d)
}

func (s *Server) icon(w http.ResponseWriter, r *http.Request) {
	cfg, _, _ := s.Store.Snapshot()
	it := cfg.Find(r.PathValue("id"))
	if it == nil || IconKind(it.Icon) != "image" {
		http.NotFound(w, r)
		return
	}
	b, ct, err := s.Icons.Get(it.Icon, it.URL)
	if err != nil {
		w.Header().Set("Cache-Control", "no-cache")
		http.Error(w, "icon unavailable", http.StatusNotFound)
		return
	}
	serveIcon(w, b, ct)
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var body struct{ Password string }
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		writeErr(w, 400, err)
		return
	}
	if err := s.Auth.Login(w, r, body.Password); err != nil {
		slog.Warn("failed admin login", "client", s.Auth.ClientAddr(r))
		writeErr(w, http.StatusUnauthorized, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// --- admin -----------------------------------------------------------------

func (s *Server) getConfig(w http.ResponseWriter, r *http.Request) {
	cfg, _, version := s.Store.Snapshot()
	resp := map[string]any{"version": version, "config": cfg, "path": s.Store.Path()}
	if err := s.Store.LoadError(); err != nil {
		resp["load_error"] = err.Error()
	}
	writeJSON(w, 200, resp)
}

func (s *Server) putConfig(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Version string         `json:"version"`
		Config  *config.Config `json:"config"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&body); err != nil || body.Config == nil {
		writeErr(w, 400, fmt.Errorf("bad request body: %v", err))
		return
	}
	v, err := s.Store.Update(body.Version, func(c *config.Config) error {
		*c = *body.Config
		return nil
	})
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]string{"version": v})
}

func (s *Server) getRaw(w http.ResponseWriter, r *http.Request) {
	raw, err := os.ReadFile(s.Store.Path())
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	resp := map[string]any{"version": config.Version(raw), "yaml": string(raw)}
	if err := s.Store.LoadError(); err != nil {
		resp["load_error"] = err.Error()
	}
	writeJSON(w, 200, resp)
}

func (s *Server) putRaw(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Version string `json:"version"`
		YAML    string `json:"yaml"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&body); err != nil {
		writeErr(w, 400, err)
		return
	}
	v, err := s.Store.Write([]byte(body.YAML), body.Version)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]string{"version": v})
}

func (s *Server) validate(w http.ResponseWriter, r *http.Request) {
	var body struct{ YAML string }
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&body); err != nil {
		writeErr(w, 400, err)
		return
	}
	if _, err := config.Parse([]byte(body.YAML)); err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) history(w http.ResponseWriter, r *http.Request) {
	h, err := s.Store.History()
	if err != nil {
		writeErr(w, 500, err)
		return
	}
	if h == nil {
		h = []config.HistoryEntry{}
	}
	writeJSON(w, 200, h)
}

func (s *Server) historyFile(w http.ResponseWriter, r *http.Request) {
	b, err := s.Store.ReadBackup(r.PathValue("name"))
	if err != nil {
		writeErr(w, 404, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write(b)
}

func (s *Server) rollback(w http.ResponseWriter, r *http.Request) {
	var body struct{ Name string }
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		writeErr(w, 400, err)
		return
	}
	v, err := s.Store.Rollback(body.Name)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	slog.Info("config rolled back", "to", body.Name, "version", v)
	writeJSON(w, 200, map[string]string{"version": v})
}

func (s *Server) notifyTest(w http.ResponseWriter, r *http.Request) {
	var n config.Notify
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&n); err != nil {
		writeErr(w, 400, err)
		return
	}
	if n.WebhookURL == "" {
		cfg, _, _ := s.Store.Snapshot()
		n = cfg.Notify
	}
	if n.WebhookURL == "" {
		writeErr(w, 400, errors.New("no webhook_url set"))
		return
	}
	msg := "Test notification from beacon"
	if err := check.Send(n, msg, map[string]string{"event": "test", "message": msg, "time": time.Now().UTC().Format(time.RFC3339)}); err != nil {
		writeErr(w, 502, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) uploadIcon(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxIcon+4096)
	f, hdr, err := r.FormFile("file")
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	ext := strings.ToLower(filepath.Ext(hdr.Filename))
	base := config.Slug(strings.TrimSuffix(filepath.Base(hdr.Filename), filepath.Ext(hdr.Filename)))
	name := base + ext
	if !fileName.MatchString(name) {
		writeErr(w, 400, errors.New("icons must be png, svg, webp, jpg, ico or gif"))
		return
	}
	if ct := contentType(name, b); !strings.HasPrefix(ct, "image/") {
		writeErr(w, 400, fmt.Errorf("not an image (%s)", ct))
		return
	}
	if err := os.WriteFile(filepath.Join(s.Icons.CustomDir(), name), b, 0o644); err != nil {
		writeErr(w, 500, err)
		return
	}
	writeJSON(w, 200, map[string]string{"icon": "file:" + name})
}

func (s *Server) iconPreview(w http.ResponseWriter, r *http.Request) {
	spec, site := r.URL.Query().Get("icon"), r.URL.Query().Get("url")
	if IconKind(spec) != "image" {
		http.NotFound(w, r)
		return
	}
	b, ct, err := s.Icons.Get(spec, site)
	if err != nil {
		http.Error(w, err.Error(), 404)
		return
	}
	serveIcon(w, b, ct)
}

// --- metrics ---------------------------------------------------------------

func (s *Server) metrics(w http.ResponseWriter, r *http.Request) {
	all := s.Monitor.All()
	ids := make([]string, 0, len(all))
	for id := range all {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var b strings.Builder
	gauge := func(name, help string) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s gauge\n", name, help, name)
	}
	lbl := func(st *check.State) string {
		return fmt.Sprintf(`id="%s",name="%s"`, esc(st.ID), esc(st.Name))
	}
	gauge("beacon_service_up", "1 if the service's primary check passes (up or degraded).")
	for _, id := range ids {
		st := all[id]
		if st.Last == nil {
			continue
		}
		fmt.Fprintf(&b, "beacon_service_up{%s} %d\n", lbl(st), b2i(st.Last.Status != check.Down))
	}
	gauge("beacon_service_degraded", "1 if the service is up but a secondary check fails.")
	for _, id := range ids {
		if st := all[id]; st.Last != nil {
			fmt.Fprintf(&b, "beacon_service_degraded{%s} %d\n", lbl(st), b2i(st.Last.Status == check.Degraded))
		}
	}
	gauge("beacon_http_duration_seconds", "HTTP probe duration.")
	for _, id := range ids {
		if st := all[id]; st.Last != nil && st.Last.HTTP != nil {
			fmt.Fprintf(&b, "beacon_http_duration_seconds{%s} %g\n", lbl(st), st.Last.HTTP.Ms/1000)
		}
	}
	gauge("beacon_ping_rtt_seconds", "Average ICMP round trip.")
	for _, id := range ids {
		st := all[id]
		if st.Last == nil {
			continue
		}
		for _, p := range []*check.PingResult{st.Last.PingIP, st.Last.PingHost} {
			if p != nil && p.OK {
				fmt.Fprintf(&b, "beacon_ping_rtt_seconds{%s,target=\"%s\"} %g\n", lbl(st), esc(p.Target), p.RTTms/1000)
			}
		}
	}
	gauge("beacon_tls_cert_not_after_timestamp_seconds", "TLS certificate expiry as a unix timestamp.")
	for _, id := range ids {
		if st := all[id]; st.Last != nil && st.Last.TLS != nil && st.Last.TLS.Error == "" {
			fmt.Fprintf(&b, "beacon_tls_cert_not_after_timestamp_seconds{%s} %d\n", lbl(st), st.Last.TLS.NotAfter.Unix())
		}
	}
	gauge("beacon_uptime_ratio", "Share of recent checks that were not down.")
	for _, id := range ids {
		st := all[id]
		fmt.Fprintf(&b, "beacon_uptime_ratio{%s} %g\n", lbl(st), st.Uptime/100)
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	io.WriteString(w, b.String())
}

func esc(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s)
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// --- helpers ---------------------------------------------------------------

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]any{"error": err.Error()})
}

func writeStoreErr(w http.ResponseWriter, err error) {
	var ve *config.ValidationError
	switch {
	case errors.Is(err, config.ErrConflict):
		writeErr(w, http.StatusConflict, err)
	case errors.As(err, &ve):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "invalid config", "problems": ve.Problems})
	case strings.HasPrefix(err.Error(), "yaml:"):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "invalid YAML", "problems": []string{err.Error()}})
	default:
		writeErr(w, 500, err)
	}
}
