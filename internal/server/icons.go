package server

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const maxIcon = 2 << 20

var (
	slugIcon = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*(\.(svg|png|webp))?$`)
	linkTag  = regexp.MustCompile(`(?is)<link\b[^>]*>`)
	relAttr  = regexp.MustCompile(`(?i)\brel\s*=\s*["']?([^"'>]+)`)
	hrefAttr = regexp.MustCompile(`(?i)\bhref\s*=\s*["']?([^"' >]+)`)
	fileName = regexp.MustCompile(`^[A-Za-z0-9._-]+\.(png|svg|webp|jpg|jpeg|ico|gif)$`)
)

// IconKind tells the frontend how to render an item's icon.
func IconKind(icon string) string {
	switch {
	case icon == "",
		strings.HasPrefix(icon, "http://"), strings.HasPrefix(icon, "https://"),
		strings.HasPrefix(icon, "file:"),
		slugIcon.MatchString(icon):
		return "image"
	default:
		return "text" // emoji or a short label, rendered as-is
	}
}

// Icons fetches remote icons once and serves them from the data dir, so the
// page works offline and browsers never call third-party CDNs.
type Icons struct {
	dir    string
	cdn    string
	client *http.Client

	mu       sync.Mutex
	negative map[string]time.Time
	inflight map[string]*sync.Mutex
}

func NewIcons(dataDir string) *Icons {
	cdn := os.Getenv("BEACON_ICON_CDN")
	if cdn == "" {
		cdn = "https://cdn.jsdelivr.net/gh/homarr-labs/dashboard-icons"
	}
	dir := filepath.Join(dataDir, "icons")
	os.MkdirAll(filepath.Join(dir, "cache"), 0o755)
	os.MkdirAll(filepath.Join(dir, "custom"), 0o755)
	return &Icons{
		dir: dir, cdn: strings.TrimRight(cdn, "/"),
		client: &http.Client{
			Timeout: 8 * time.Second,
			// Favicons are usually on internal hosts with self-signed certs.
			Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, Proxy: http.ProxyFromEnvironment}, //nolint:gosec // icons only
		},
		negative: map[string]time.Time{},
		inflight: map[string]*sync.Mutex{},
	}
}

func (ic *Icons) CustomDir() string { return filepath.Join(ic.dir, "custom") }

// Get returns icon bytes for an item's icon spec; siteURL is used for
// favicon discovery when spec is empty.
func (ic *Icons) Get(spec, siteURL string) ([]byte, string, error) {
	if name, ok := strings.CutPrefix(spec, "file:"); ok {
		if !fileName.MatchString(name) {
			return nil, "", errors.New("bad file name")
		}
		b, err := os.ReadFile(filepath.Join(ic.CustomDir(), name))
		return b, contentType(name, b), err
	}
	key := spec
	if key == "" {
		key = "favicon:" + siteOrigin(siteURL)
	}
	sum := sha256.Sum256([]byte(key))
	h := hex.EncodeToString(sum[:16])
	cached := filepath.Join(ic.dir, "cache", h)
	if b, err := os.ReadFile(cached); err == nil {
		ct, _ := os.ReadFile(cached + ".type")
		return b, string(ct), nil
	}

	ic.mu.Lock()
	if until, bad := ic.negative[key]; bad && time.Now().Before(until) {
		ic.mu.Unlock()
		return nil, "", errors.New("not found (cached)")
	}
	lk := ic.inflight[key]
	if lk == nil {
		lk = &sync.Mutex{}
		ic.inflight[key] = lk
	}
	ic.mu.Unlock()
	lk.Lock()
	defer lk.Unlock()
	if b, err := os.ReadFile(cached); err == nil { // fetched while we waited
		ct, _ := os.ReadFile(cached + ".type")
		return b, string(ct), nil
	}

	b, ct, err := ic.fetch(spec, siteURL)
	if err != nil {
		ic.mu.Lock()
		ic.negative[key] = time.Now().Add(time.Hour)
		ic.mu.Unlock()
		return nil, "", err
	}
	os.WriteFile(cached, b, 0o644)
	os.WriteFile(cached+".type", []byte(ct), 0o644)
	return b, ct, nil
}

func (ic *Icons) fetch(spec, siteURL string) ([]byte, string, error) {
	switch {
	case strings.HasPrefix(spec, "http://"), strings.HasPrefix(spec, "https://"):
		return ic.download(spec)
	case slugIcon.MatchString(spec):
		if strings.Contains(spec, ".") {
			ext := filepath.Ext(spec)
			return ic.download(fmt.Sprintf("%s/%s/%s", ic.cdn, ext[1:], spec))
		}
		if b, ct, err := ic.download(fmt.Sprintf("%s/svg/%s.svg", ic.cdn, spec)); err == nil {
			return b, ct, nil
		}
		return ic.download(fmt.Sprintf("%s/png/%s.png", ic.cdn, spec))
	case spec == "":
		return ic.favicon(siteURL)
	}
	return nil, "", errors.New("not an image icon")
}

func (ic *Icons) favicon(siteURL string) ([]byte, string, error) {
	origin := siteOrigin(siteURL)
	if origin == "" {
		return nil, "", errors.New("no site to take a favicon from")
	}
	base, _ := url.Parse(siteURL)
	// Prefer what the page declares (apple-touch-icon is usually larger).
	if resp, err := ic.client.Get(siteURL); err == nil {
		page, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
		resp.Body.Close()
		if resp.Request != nil && resp.Request.URL != nil {
			base = resp.Request.URL // after redirects
		}
		var best string
		bestScore := 0
		for _, tag := range linkTag.FindAll(page, -1) {
			rel := relAttr.FindSubmatch(tag)
			href := hrefAttr.FindSubmatch(tag)
			if rel == nil || href == nil {
				continue
			}
			r := strings.ToLower(string(rel[1]))
			score := 0
			switch {
			case strings.Contains(r, "apple-touch-icon"):
				score = 3
			case strings.Contains(r, "icon") && bytes.Contains(bytes.ToLower(tag), []byte(".svg")):
				score = 2
			case strings.Contains(r, "icon"):
				score = 1
			}
			if score > bestScore {
				bestScore, best = score, string(href[1])
			}
		}
		if best != "" && !strings.HasPrefix(best, "data:") {
			if u, err := base.Parse(best); err == nil {
				if b, ct, err := ic.download(u.String()); err == nil {
					return b, ct, nil
				}
			}
		}
	}
	return ic.download(origin + "/favicon.ico")
}

func (ic *Icons) download(u string) ([]byte, string, error) {
	resp, err := ic.client.Get(u)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("%s: %s", u, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxIcon+1))
	if err != nil {
		return nil, "", err
	}
	if len(b) > maxIcon {
		return nil, "", errors.New("icon too large")
	}
	ct := contentType(u, b)
	if !strings.HasPrefix(ct, "image/") {
		return nil, "", fmt.Errorf("%s is not an image (%s)", u, ct)
	}
	return b, ct, nil
}

func contentType(name string, b []byte) string {
	lower := strings.ToLower(name)
	head := bytes.ToLower(b[:min(len(b), 512)])
	if strings.HasSuffix(lower, ".svg") || bytes.Contains(head, []byte("<svg")) {
		return "image/svg+xml"
	}
	if strings.HasSuffix(lower, ".ico") {
		return "image/x-icon"
	}
	return http.DetectContentType(b)
}

func siteOrigin(s string) string {
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// serveIcon writes image bytes with headers that neuter scripts inside SVGs.
func serveIcon(w http.ResponseWriter, b []byte, ct string) {
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "public, max-age=604800")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
	w.Write(b)
}
