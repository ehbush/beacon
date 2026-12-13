// Package config defines the beacon configuration schema and the file-backed
// store. The YAML file is the single source of truth: the web admin, the CLI
// and hand edits all read and write the same file.
package config

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

type Config struct {
	Title      string        `yaml:"title" json:"title"`
	Subtitle   string        `yaml:"subtitle,omitempty" json:"subtitle"`
	Theme      string        `yaml:"theme,omitempty" json:"theme"`   // auto | dark | light
	Accent     string        `yaml:"accent,omitempty" json:"accent"` // CSS color
	Background string        `yaml:"background,omitempty" json:"background"`
	Search     Search        `yaml:"search,omitempty" json:"search"`
	Checks     CheckDefaults `yaml:"checks,omitempty" json:"checks"`
	Network    Network       `yaml:"network,omitempty" json:"network"`
	Notify     Notify        `yaml:"notify,omitempty" json:"notify"`
	Groups     []Group       `yaml:"groups" json:"groups"`
}

type Search struct {
	// Engine URL with {q} placeholder.
	Engine string `yaml:"engine,omitempty" json:"engine"`
	// Bangs: typing "!yt cats" uses the "yt" URL.
	Bangs []Bang `yaml:"bangs,omitempty" json:"bangs"`
}

type Bang struct {
	Key string `yaml:"key" json:"key"`
	URL string `yaml:"url" json:"url"`
}

type CheckDefaults struct {
	Interval     Duration `yaml:"interval,omitempty" json:"interval"`
	Timeout      Duration `yaml:"timeout,omitempty" json:"timeout"`
	CertWarnDays int      `yaml:"cert_warn_days,omitempty" json:"cert_warn_days"`
	// HistoryDays is how long check results and state changes are kept.
	HistoryDays int `yaml:"history_days,omitempty" json:"history_days"`
	// DNSServer is an optional resolver (e.g. your Pi-hole) used for checks
	// instead of the system resolver. host or host:port.
	DNSServer string `yaml:"dns_server,omitempty" json:"dns_server"`
}

type Network struct {
	// Clients whose address falls in these CIDRs get each item's internal url;
	// everyone else gets external_url when one is set.
	InternalCIDRs []string `yaml:"internal_cidrs,omitempty" json:"internal_cidrs"`
}

type Notify struct {
	WebhookURL string `yaml:"webhook_url,omitempty" json:"webhook_url"`
	Format     string `yaml:"format,omitempty" json:"format"` // ntfy | json
}

type Group struct {
	Name      string `yaml:"name" json:"name"`
	Collapsed bool   `yaml:"collapsed,omitempty" json:"collapsed"`
	Items     []Item `yaml:"items" json:"items"`
}

type Item struct {
	ID          string `yaml:"id,omitempty" json:"id"`
	Name        string `yaml:"name" json:"name"`
	URL         string `yaml:"url" json:"url"`
	ExternalURL string `yaml:"external_url,omitempty" json:"external_url"`
	// Icon: a dashboard-icons slug ("proxmox"), an http(s) URL, "file:name.png"
	// (uploaded), an emoji, or empty for the site's favicon.
	Icon        string `yaml:"icon,omitempty" json:"icon"`
	Description string `yaml:"description,omitempty" json:"description"`
	// Check makes this a monitored service. Omit it for a plain link.
	Check *Check `yaml:"check,omitempty" json:"check"`
}

type Check struct {
	// URL probed over HTTP(S). Defaults to the item url when it is http(s).
	// Set to "none" to skip the HTTP probe.
	URL string `yaml:"url,omitempty" json:"url"`
	// Host is the DNS name to resolve and ping. Defaults to the URL's host.
	Host string `yaml:"host,omitempty" json:"host"`
	// IP is pinged directly, and compared with what DNS returns.
	IP string `yaml:"ip,omitempty" json:"ip"`
	// TCP ports to probe, as "port" (on host/ip) or "host:port".
	TCP []string `yaml:"tcp,omitempty" json:"tcp"`
	// ExpectStatus lists acceptable HTTP codes. Empty means any code < 400.
	ExpectStatus []int `yaml:"expect_status,omitempty" json:"expect_status"`
	// Insecure accepts invalid TLS for the HTTP probe (the certificate is
	// still inspected and reported).
	Insecure bool `yaml:"insecure,omitempty" json:"insecure"`
	// NoPing disables ICMP (for hosts that drop it).
	NoPing   bool     `yaml:"no_ping,omitempty" json:"no_ping"`
	Interval Duration `yaml:"interval,omitempty" json:"interval"`
}

// Duration marshals as a Go duration string ("60s") in YAML and JSON.
type Duration time.Duration

func (d Duration) D() time.Duration { return time.Duration(d) }

func (d Duration) String() string {
	if d == 0 {
		return ""
	}
	return time.Duration(d).String()
}

func (d Duration) MarshalYAML() (any, error) { return d.String(), nil }

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	return d.parse(n.Value)
}

func (d Duration) MarshalJSON() ([]byte, error) { return []byte(strconv.Quote(d.String())), nil }

func (d *Duration) UnmarshalJSON(b []byte) error {
	s, err := strconv.Unquote(string(b))
	if err != nil {
		return d.parse(string(b))
	}
	return d.parse(s)
}

func (d Duration) IsZero() bool { return d == 0 }

func (d *Duration) parse(s string) error {
	s = strings.TrimSpace(s)
	if s == "" || s == "0" {
		*d = 0
		return nil
	}
	if n, err := strconv.Atoi(s); err == nil { // bare number = seconds
		*d = Duration(time.Duration(n) * time.Second)
		return nil
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q", s)
	}
	*d = Duration(v)
	return nil
}

// Defaults applied in memory (never written back unless the user set them).
const (
	DefaultInterval     = 60 * time.Second
	DefaultTimeout      = 5 * time.Second
	DefaultCertWarnDays = 21
	DefaultHistoryDays  = 30
	DefaultEngine       = "https://duckduckgo.com/?q={q}"
)

func (c *Config) Interval() time.Duration {
	if c.Checks.Interval > 0 {
		return c.Checks.Interval.D()
	}
	return DefaultInterval
}

func (c *Config) Timeout() time.Duration {
	if c.Checks.Timeout > 0 {
		return c.Checks.Timeout.D()
	}
	return DefaultTimeout
}

func (c *Config) HistoryDays() int {
	if c.Checks.HistoryDays > 0 {
		return c.Checks.HistoryDays
	}
	return DefaultHistoryDays
}

func (c *Config) CertWarnDays() int {
	if c.Checks.CertWarnDays > 0 {
		return c.Checks.CertWarnDays
	}
	return DefaultCertWarnDays
}

// Parse decodes and validates YAML, then fills derived fields (item IDs).
func Parse(data []byte) (*Config, error) {
	var c Config
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true) // catch typos like "chek:"
	if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("yaml: %w", err)
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	c.Normalize()
	return &c, nil
}

// Marshal renders the config as YAML with a short header.
func Marshal(c *Config) ([]byte, error) {
	var b strings.Builder
	b.WriteString("# beacon configuration. Edit here, in the web admin, or with the beacon CLI.\n")
	b.WriteString("# Saves from the web admin rewrite this file and drop comments; the raw YAML\n")
	b.WriteString("# editor in the admin panel keeps the file exactly as you type it.\n")
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	if err := enc.Encode(c); err != nil {
		return nil, err
	}
	enc.Close()
	return []byte(unescapeRunes(b.String())), nil
}

// yaml.v3 writes emoji as "\U0001F3AC" escapes. Turn them back into the
// characters so the file stays pleasant to edit. Only double-quoted values
// are touched: that is the only place YAML treats \U as an escape.
var dqValue = regexp.MustCompile(`(?m)^(\s*(?:- )?(?:[^\s"#][^"#]*?: )?)("(?:[^"\\]|\\.)*")[ \t]*$`)

func unescapeRunes(s string) string {
	return dqValue.ReplaceAllStringFunc(s, func(line string) string {
		m := dqValue.FindStringSubmatch(line)
		q := m[2]
		var b strings.Builder
		for i := 0; i < len(q); i++ {
			if q[i] == '\\' && i+1 < len(q) {
				if q[i+1] == 'U' && i+10 <= len(q) {
					if n, err := strconv.ParseUint(q[i+2:i+10], 16, 32); err == nil && utf8.ValidRune(rune(n)) {
						b.WriteRune(rune(n))
						i += 9
						continue
					}
				}
				b.WriteByte(q[i])
				b.WriteByte(q[i+1])
				i++
				continue
			}
			b.WriteByte(q[i])
		}
		return m[1] + b.String()
	})
}

var slugRe = regexp.MustCompile(`[^a-z0-9]+`)

func Slug(s string) string {
	s = strings.Trim(slugRe.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if s == "" {
		s = "item"
	}
	return s
}

// Normalize assigns stable unique IDs to items that lack one.
func (c *Config) Normalize() {
	seen := map[string]bool{}
	for gi := range c.Groups {
		for ii := range c.Groups[gi].Items {
			it := &c.Groups[gi].Items[ii]
			if it.ID != "" {
				seen[it.ID] = true
			}
		}
	}
	for gi := range c.Groups {
		for ii := range c.Groups[gi].Items {
			it := &c.Groups[gi].Items[ii]
			if it.ID != "" {
				continue
			}
			base := Slug(it.Name)
			id := base
			for n := 2; seen[id]; n++ {
				id = fmt.Sprintf("%s-%d", base, n)
			}
			seen[id] = true
			it.ID = id
		}
	}
}

// Items returns pointers to every item, in display order.
func (c *Config) Items() []*Item {
	var out []*Item
	for gi := range c.Groups {
		for ii := range c.Groups[gi].Items {
			out = append(out, &c.Groups[gi].Items[ii])
		}
	}
	return out
}

func (c *Config) Find(id string) *Item {
	for _, it := range c.Items() {
		if it.ID == id {
			return it
		}
	}
	return nil
}

// Validate reports every problem at once so the user can fix them in one go.
func (c *Config) Validate() error {
	var errs []string
	add := func(f string, a ...any) { errs = append(errs, fmt.Sprintf(f, a...)) }

	switch c.Theme {
	case "", "auto", "dark", "light":
	default:
		add("theme must be auto, dark or light")
	}
	if c.Search.Engine != "" && !strings.Contains(c.Search.Engine, "{q}") {
		add("search.engine must contain {q}")
	}
	for i, b := range c.Search.Bangs {
		if b.Key == "" || !strings.Contains(b.URL, "{q}") {
			add("search.bangs[%d]: needs a key and a url containing {q}", i)
		}
	}
	if c.Checks.Interval > 0 && c.Checks.Interval.D() < 10*time.Second {
		add("checks.interval must be at least 10s")
	}
	if c.Checks.HistoryDays < 0 || c.Checks.HistoryDays > 400 {
		add("checks.history_days must be between 1 and 400")
	}
	if c.Checks.Timeout > 0 && c.Checks.Timeout.D() > 60*time.Second {
		add("checks.timeout must be at most 60s")
	}
	for _, cidr := range c.Network.InternalCIDRs {
		if _, err := netip.ParsePrefix(cidr); err != nil {
			add("network.internal_cidrs: %q is not a CIDR", cidr)
		}
	}
	if c.Notify.WebhookURL != "" {
		if u, err := url.Parse(c.Notify.WebhookURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			add("notify.webhook_url must be an http(s) URL")
		}
	}
	switch c.Notify.Format {
	case "", "ntfy", "json":
	default:
		add("notify.format must be ntfy or json")
	}

	ids := map[string]string{}
	for gi, g := range c.Groups {
		if strings.TrimSpace(g.Name) == "" {
			add("groups[%d]: name is required", gi)
		}
		for ii, it := range g.Items {
			where := fmt.Sprintf("%s › %s", g.Name, orStr(it.Name, fmt.Sprintf("item %d", ii+1)))
			if strings.TrimSpace(it.Name) == "" {
				add("%s: name is required", where)
			}
			if it.ID != "" {
				if prev, dup := ids[it.ID]; dup {
					add("%s: id %q is already used by %s", where, it.ID, prev)
				}
				ids[it.ID] = where
			}
			if err := validURL(it.URL, false); err != nil {
				add("%s: url %v", where, err)
			}
			if it.ExternalURL != "" {
				if err := validURL(it.ExternalURL, false); err != nil {
					add("%s: external_url %v", where, err)
				}
			}
			if it.Check != nil {
				for _, e := range it.Check.problems(it.URL) {
					add("%s: check.%s", where, e)
				}
			}
		}
	}
	if len(errs) > 0 {
		return &ValidationError{Problems: errs}
	}
	return nil
}

func (ch *Check) problems(itemURL string) []string {
	var errs []string
	if ch.URL != "" && ch.URL != "none" {
		if err := validURL(ch.URL, true); err != nil {
			errs = append(errs, "url "+err.Error())
		}
	}
	if ch.IP != "" {
		if _, err := netip.ParseAddr(ch.IP); err != nil {
			errs = append(errs, fmt.Sprintf("ip %q is not an IP address", ch.IP))
		}
	}
	for _, t := range ch.TCP {
		if _, err := strconv.Atoi(t); err == nil {
			continue
		}
		if _, p, err := net.SplitHostPort(t); err != nil || p == "" {
			errs = append(errs, fmt.Sprintf("tcp %q must be a port or host:port", t))
		}
	}
	for _, s := range ch.ExpectStatus {
		if s < 100 || s > 599 {
			errs = append(errs, fmt.Sprintf("expect_status %d is not an HTTP status", s))
		}
	}
	if ch.Interval > 0 && ch.Interval.D() < 10*time.Second {
		errs = append(errs, "interval must be at least 10s")
	}
	if ch.URL == "none" && ch.Host == "" && ch.IP == "" && len(ch.TCP) == 0 {
		if u, err := url.Parse(itemURL); err != nil || u.Hostname() == "" {
			errs = append(errs, "nothing to check: set url, host, ip or tcp")
		}
	}
	return errs
}

func validURL(s string, httpOnly bool) error {
	if strings.TrimSpace(s) == "" {
		return errors.New("is required")
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme == "" {
		return fmt.Errorf("%q is not an absolute URL", s)
	}
	if httpOnly && u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%q must be http or https", s)
	}
	if (u.Scheme == "http" || u.Scheme == "https") && u.Host == "" {
		return fmt.Errorf("%q has no host", s)
	}
	if u.Scheme == "javascript" || u.Scheme == "data" || u.Scheme == "vbscript" {
		return fmt.Errorf("scheme %q is not allowed", u.Scheme)
	}
	return nil
}

func orStr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

type ValidationError struct{ Problems []string }

func (e *ValidationError) Error() string {
	return "invalid config:\n  - " + strings.Join(e.Problems, "\n  - ")
}
