// Package check runs the health probes behind a monitored service: DNS
// resolution, ICMP ping by IP and by name, HTTP status, TLS certificate and
// TCP ports.
package check

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	probing "github.com/prometheus-community/pro-bing"

	"beacon/internal/config"
)

type Status string

const (
	Up       Status = "up"
	Degraded Status = "degraded"
	Down     Status = "down"
	Unknown  Status = "unknown"
)

type Result struct {
	Status    Status       `json:"status"`
	Reason    string       `json:"reason,omitempty"`
	CheckedAt time.Time    `json:"checked_at"`
	Duration  float64      `json:"duration_ms"`
	DNS       *DNSResult   `json:"dns,omitempty"`
	PingIP    *PingResult  `json:"ping_ip,omitempty"`
	PingHost  *PingResult  `json:"ping_host,omitempty"`
	HTTP      *HTTPResult  `json:"http,omitempty"`
	TLS       *TLSResult   `json:"tls,omitempty"`
	TCP       []*TCPResult `json:"tcp,omitempty"`
}

type DNSResult struct {
	Host  string   `json:"host"`
	Addrs []string `json:"addrs,omitempty"`
	OK    bool     `json:"ok"`
	// Matches is set when an expected IP is configured: false means DNS
	// points somewhere other than where you said the machine is.
	Matches *bool   `json:"matches,omitempty"`
	Ms      float64 `json:"ms"`
	Error   string  `json:"error,omitempty"`
}

type PingResult struct {
	Target string  `json:"target"`
	Addr   string  `json:"addr,omitempty"`
	OK     bool    `json:"ok"`
	RTTms  float64 `json:"rtt_ms"`
	Loss   float64 `json:"loss_pct"`
	Error  string  `json:"error,omitempty"`
}

type HTTPResult struct {
	URL   string  `json:"url"`
	Code  int     `json:"code,omitempty"`
	OK    bool    `json:"ok"`
	Ms    float64 `json:"ms"`
	Error string  `json:"error,omitempty"`
}

type TLSResult struct {
	Addr        string    `json:"addr"`
	Subject     string    `json:"subject,omitempty"`
	Issuer      string    `json:"issuer,omitempty"`
	DNSNames    []string  `json:"dns_names,omitempty"`
	NotBefore   time.Time `json:"not_before"`
	NotAfter    time.Time `json:"not_after"`
	DaysLeft    int       `json:"days_left"`
	Verified    bool      `json:"verified"`
	VerifyError string    `json:"verify_error,omitempty"`
	Warn        bool      `json:"warn"`
	Error       string    `json:"error,omitempty"`
}

type TCPResult struct {
	Addr  string  `json:"addr"`
	OK    bool    `json:"ok"`
	Ms    float64 `json:"ms"`
	Error string  `json:"error,omitempty"`
}

// Prober carries settings shared by all checks.
type Prober struct {
	Timeout      time.Duration
	CertWarnDays int
	Resolver     *net.Resolver
	dialer       *net.Dialer
	secure       *http.Client
	insecure     *http.Client
}

func NewProber(cfg *config.Config) *Prober {
	p := &Prober{
		Timeout:      cfg.Timeout(),
		CertWarnDays: cfg.CertWarnDays(),
		Resolver:     net.DefaultResolver,
	}
	if srv := cfg.Checks.DNSServer; srv != "" {
		if _, _, err := net.SplitHostPort(srv); err != nil {
			srv = net.JoinHostPort(srv, "53")
		}
		p.Resolver = &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, network, srv)
			},
		}
	}
	p.dialer = &net.Dialer{Timeout: p.Timeout, Resolver: p.Resolver}
	p.secure = p.client(false)
	p.insecure = p.client(true)
	return p
}

func (p *Prober) client(insecure bool) *http.Client {
	tr := &http.Transport{
		DialContext:         p.dialer.DialContext,
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: insecure}, //nolint:gosec // opt-in per service
		TLSHandshakeTimeout: p.Timeout,
		DisableKeepAlives:   true, // every check measures a fresh connection
		Proxy:               http.ProxyFromEnvironment,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   p.Timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			return nil
		},
	}
}

// Target is the resolved list of things to probe for one item.
type Target struct {
	HTTPURL      string
	Host         string // DNS name, empty if the URL host is an IP
	IP           string
	TCP          []string
	ExpectStatus []int
	Insecure     bool
	Ping         bool
}

// TargetFor derives probe targets from an item's url and check block.
func TargetFor(it *config.Item) Target {
	ch := it.Check
	t := Target{IP: ch.IP, ExpectStatus: ch.ExpectStatus, Insecure: ch.Insecure, Ping: !ch.NoPing, Host: ch.Host}
	u, _ := url.Parse(it.URL)
	switch {
	case ch.URL == "none":
	case ch.URL != "":
		t.HTTPURL = ch.URL
	case u != nil && (u.Scheme == "http" || u.Scheme == "https"):
		t.HTTPURL = it.URL
	}
	if t.Host == "" && u != nil {
		if h := u.Hostname(); h != "" {
			if _, err := netip.ParseAddr(h); err == nil {
				if t.IP == "" {
					t.IP = h
				}
			} else {
				t.Host = h
			}
		}
	}
	base := t.Host
	if base == "" {
		base = t.IP
	}
	for _, tc := range ch.TCP {
		if _, err := strconv.Atoi(tc); err == nil {
			tc = net.JoinHostPort(base, tc)
		}
		t.TCP = append(t.TCP, tc)
	}
	return t
}

// Run executes every applicable probe concurrently and derives a status.
func (p *Prober) Run(ctx context.Context, t Target) *Result {
	start := time.Now()
	r := &Result{CheckedAt: start.UTC()}
	var wg sync.WaitGroup
	goDo := func(fn func()) { wg.Add(1); go func() { defer wg.Done(); fn() }() }

	// DNS first: the name ping needs its answer.
	if t.Host != "" {
		r.DNS = p.dns(ctx, t.Host, t.IP)
	}
	if t.Ping && t.IP != "" {
		goDo(func() { r.PingIP = p.ping(ctx, t.IP, t.IP) })
	}
	// Ping what the name resolves to, unless the name already resolves to
	// the IP pinged above (then that result is reused below).
	nameIsIP := t.IP != "" && r.DNS != nil && slices.Contains(r.DNS.Addrs, t.IP)
	if t.Ping && r.DNS != nil && r.DNS.OK && !nameIsIP {
		addr := r.DNS.Addrs[0]
		goDo(func() { r.PingHost = p.ping(ctx, t.Host, addr) })
	}
	if t.HTTPURL != "" {
		goDo(func() { r.HTTP = p.http(ctx, t) })
		if strings.HasPrefix(t.HTTPURL, "https://") {
			goDo(func() { r.TLS = p.tls(ctx, t.HTTPURL) })
		}
	}
	r.TCP = make([]*TCPResult, len(t.TCP))
	for i, addr := range t.TCP {
		goDo(func() { r.TCP[i] = p.tcp(ctx, addr) })
	}
	wg.Wait()
	if len(r.TCP) == 0 {
		r.TCP = nil
	}
	if t.Ping && nameIsIP && r.PingIP != nil {
		cp := *r.PingIP
		cp.Target = t.Host
		r.PingHost = &cp
	}
	r.Duration = ms(time.Since(start))
	r.Status, r.Reason = evaluate(r)
	return r
}

// evaluate: the primary probe (HTTP, else TCP, else ping) decides up/down;
// any secondary failure or certificate problem makes it degraded.
func evaluate(r *Result) (Status, string) {
	var problems []string
	primaryDown := ""

	pings := []*PingResult{}
	if r.PingIP != nil {
		pings = append(pings, r.PingIP)
	}
	if r.PingHost != nil && (r.PingIP == nil || r.PingHost.Addr != r.PingIP.Addr) {
		pings = append(pings, r.PingHost)
	}
	permDenied := func(pr *PingResult) bool { return strings.Contains(pr.Error, "not permitted") }

	switch {
	case r.HTTP != nil:
		if !r.HTTP.OK {
			primaryDown = "HTTP " + firstNonEmpty(r.HTTP.Error, strconv.Itoa(r.HTTP.Code))
		}
	case len(r.TCP) > 0:
		for _, t := range r.TCP {
			if !t.OK {
				primaryDown = "TCP " + t.Addr + " closed"
				break
			}
		}
	case len(pings) > 0:
		allDown := true
		for _, pr := range pings {
			if pr.OK || permDenied(pr) {
				allDown = false
			}
		}
		if allDown {
			primaryDown = "host not responding to ping"
		}
	case r.DNS != nil:
		if !r.DNS.OK {
			primaryDown = "DNS: " + r.DNS.Error
		}
	}

	if r.DNS != nil {
		if !r.DNS.OK {
			problems = append(problems, "DNS lookup failed")
		} else if r.DNS.Matches != nil && !*r.DNS.Matches {
			problems = append(problems, "DNS does not match expected IP")
		}
	}
	for _, pr := range pings {
		if !pr.OK && !permDenied(pr) {
			problems = append(problems, "no ping reply from "+pr.Target)
		}
	}
	if r.HTTP != nil {
		for _, t := range r.TCP {
			if !t.OK {
				problems = append(problems, "TCP "+t.Addr+" closed")
			}
		}
	}
	if r.TLS != nil && r.TLS.Error == "" {
		switch {
		case r.TLS.DaysLeft < 0:
			problems = append(problems, "certificate expired")
		case r.TLS.Warn:
			problems = append(problems, fmt.Sprintf("certificate expires in %d days", r.TLS.DaysLeft))
		}
	}

	if primaryDown != "" {
		return Down, primaryDown
	}
	if len(problems) > 0 {
		return Degraded, strings.Join(problems, "; ")
	}
	return Up, ""
}

func (p *Prober) dns(ctx context.Context, host, expectIP string) *DNSResult {
	ctx, cancel := context.WithTimeout(ctx, p.Timeout)
	defer cancel()
	start := time.Now()
	addrs, err := p.Resolver.LookupHost(ctx, host)
	r := &DNSResult{Host: host, Ms: ms(time.Since(start))}
	if err != nil {
		r.Error = cleanErr(err)
		return r
	}
	// IPv4 first (what most homelab ping targets expect), then a stable
	// order: resolvers rotate answers, which would otherwise look like change.
	slices.SortFunc(addrs, func(a, b string) int {
		if d := boolInt(strings.Contains(a, ":")) - boolInt(strings.Contains(b, ":")); d != 0 {
			return d
		}
		return strings.Compare(a, b)
	})
	r.OK, r.Addrs = len(addrs) > 0, addrs
	if expectIP != "" {
		m := slices.Contains(addrs, expectIP)
		r.Matches = &m
	}
	return r
}

// ping uses unprivileged ICMP datagram sockets, so the process needs no root
// or CAP_NET_RAW; the kernel must allow its group via
// net.ipv4.ping_group_range (Docker and Podman set this by default).
func (p *Prober) ping(ctx context.Context, label, addr string) *PingResult {
	r := &PingResult{Target: label, Addr: addr}
	pinger, err := probing.NewPinger(addr)
	if err != nil {
		r.Error = cleanErr(err)
		return r
	}
	pinger.SetPrivileged(os.Getenv("BEACON_PRIVILEGED_PING") == "1")
	pinger.Count = 3
	pinger.Interval = 200 * time.Millisecond
	pinger.Timeout = min(p.Timeout, 3*time.Second)
	if err := pinger.RunWithContext(ctx); err != nil {
		msg := cleanErr(err)
		if strings.Contains(msg, "permission denied") || strings.Contains(msg, "operation not permitted") {
			msg = "ping not permitted in this environment (see net.ipv4.ping_group_range): " + msg
		}
		r.Error = msg
		return r
	}
	st := pinger.Statistics()
	r.Loss = st.PacketLoss
	r.OK = st.PacketsRecv > 0
	r.RTTms = ms(st.AvgRtt)
	if !r.OK {
		r.Error = "no reply"
	}
	return r
}

func (p *Prober) http(ctx context.Context, t Target) *HTTPResult {
	r := &HTTPResult{URL: t.HTTPURL}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.HTTPURL, nil)
	if err != nil {
		r.Error = cleanErr(err)
		return r
	}
	req.Header.Set("User-Agent", "beacon-healthcheck/1")
	c := p.secure
	if t.Insecure {
		c = p.insecure
	}
	start := time.Now()
	resp, err := c.Do(req)
	if err != nil {
		r.Ms = ms(time.Since(start))
		r.Error = cleanErr(err)
		return r
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	r.Ms = ms(time.Since(start))
	r.Code = resp.StatusCode
	if len(t.ExpectStatus) > 0 {
		r.OK = slices.Contains(t.ExpectStatus, resp.StatusCode)
	} else {
		r.OK = resp.StatusCode < 400
	}
	return r
}

// tls handshakes separately from the HTTP probe so the certificate is
// reported even when the HTTP probe skips verification or follows a
// redirect elsewhere.
func (p *Prober) tls(ctx context.Context, rawURL string) *TLSResult {
	u, _ := url.Parse(rawURL)
	host, port := u.Hostname(), u.Port()
	if port == "" {
		port = "443"
	}
	addr := net.JoinHostPort(host, port)
	r := &TLSResult{Addr: addr}
	ctx, cancel := context.WithTimeout(ctx, p.Timeout)
	defer cancel()
	d := tls.Dialer{NetDialer: p.dialer, Config: &tls.Config{InsecureSkipVerify: true, ServerName: host}} //nolint:gosec // we verify below
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		r.Error = cleanErr(err)
		return r
	}
	defer conn.Close()
	certs := conn.(*tls.Conn).ConnectionState().PeerCertificates
	if len(certs) == 0 {
		r.Error = "no certificate"
		return r
	}
	leaf := certs[0]
	r.Subject = leaf.Subject.CommonName
	r.Issuer = firstNonEmpty(leaf.Issuer.CommonName, strings.Join(leaf.Issuer.Organization, ", "))
	r.DNSNames = leaf.DNSNames
	r.NotBefore, r.NotAfter = leaf.NotBefore.UTC(), leaf.NotAfter.UTC()
	r.DaysLeft = int(time.Until(leaf.NotAfter).Hours() / 24)
	if time.Until(leaf.NotAfter) < 0 {
		r.DaysLeft = -1 - int(time.Since(leaf.NotAfter).Hours()/24)
	}
	r.Warn = r.DaysLeft <= p.CertWarnDays

	inter := x509.NewCertPool()
	for _, c := range certs[1:] {
		inter.AddCert(c)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: host, Intermediates: inter}); err != nil {
		r.VerifyError = cleanErr(err)
	} else {
		r.Verified = true
	}
	return r
}

func (p *Prober) tcp(ctx context.Context, addr string) *TCPResult {
	r := &TCPResult{Addr: addr}
	start := time.Now()
	conn, err := p.dialer.DialContext(ctx, "tcp", addr)
	r.Ms = ms(time.Since(start))
	if err != nil {
		r.Error = cleanErr(err)
		return r
	}
	conn.Close()
	r.OK = true
	return r
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

// cleanErr strips Go's long "Get \"url\": dial tcp ...:" prefixes.
func cleanErr(err error) string {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		if dnsErr.IsNotFound {
			return "no such host"
		}
		if dnsErr.IsTimeout {
			return "DNS timeout"
		}
		return dnsErr.Err
	}
	if errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err) {
		return "timeout"
	}
	var cie x509.CertificateInvalidError
	if errors.As(err, &cie) {
		return cie.Error()
	}
	var uae x509.UnknownAuthorityError
	if errors.As(err, &uae) {
		return "certificate signed by unknown authority"
	}
	var he x509.HostnameError
	if errors.As(err, &he) {
		return he.Error()
	}
	for _, known := range []struct {
		err error
		msg string
	}{
		{syscall.ECONNREFUSED, "connection refused"},
		{syscall.ECONNRESET, "connection reset by peer"},
		{syscall.EHOSTUNREACH, "host unreachable"},
		{syscall.ENETUNREACH, "network unreachable"},
		{io.EOF, "connection closed unexpectedly"},
		{io.ErrUnexpectedEOF, "connection closed unexpectedly"},
	} {
		if errors.Is(err, known.err) {
			return known.msg
		}
	}
	// Drop Go's `Get "url": read tcp a->b:` wrapping; the URL and addresses
	// are shown next to the error anyway.
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	var oe *net.OpError
	if errors.As(err, &oe) && oe.Err != nil {
		err = oe.Err
	}
	return err.Error()
}
