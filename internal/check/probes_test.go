package check

import (
	"errors"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"beacon/internal/config"
	"beacon/internal/history"
)

func keys(ps []Probe) map[string]Probe {
	m := map[string]Probe{}
	for _, p := range ps {
		m[p.Key] = p
	}
	return m
}

func TestProbesBreakdown(t *testing.T) {
	no := false
	// DNS drift: the name points elsewhere, so both pings are shown.
	drift := &Result{
		DNS:      &DNSResult{Host: "example.com", OK: true, Addrs: []string{"93.184.215.14"}, Matches: &no},
		PingIP:   &PingResult{Target: "10.0.0.9", Addr: "10.0.0.9", Error: "no reply"},
		PingHost: &PingResult{Target: "example.com", Addr: "93.184.215.14", OK: true, RTTms: 12},
	}
	p := keys(Probes(drift))
	if p["dns"].State != Warn || p["dns"].Short != "DNS ≠ IP" {
		t.Fatalf("dns %+v", p["dns"])
	}
	if p["ping_ip"].State != Fail || p["ping_ip"].Short != "Ping IP" || p["ping_host"].State != OK || p["ping_host"].Short != "Ping DNS 12 ms" {
		t.Fatalf("pings %+v / %+v", p["ping_ip"], p["ping_host"])
	}

	// Name resolves to the configured IP: one ping, not two copies.
	same := &Result{
		PingIP:   &PingResult{Target: "10.0.0.5", Addr: "10.0.0.5", OK: true, RTTms: 0.4},
		PingHost: &PingResult{Target: "nas.lan", Addr: "10.0.0.5", OK: true, RTTms: 0.4},
	}
	if ps := Probes(same); len(ps) != 1 || ps[0].Short != "Ping <1 ms" {
		t.Fatalf("same addr %+v", ps)
	}

	na := &Result{PingIP: &PingResult{Addr: "1.1.1.1", Target: "1.1.1.1", Error: "ping not permitted in this environment"}}
	if ps := Probes(na); ps[0].State != NA || ps[0].Value != 0 {
		t.Fatalf("na %+v", ps)
	}

	cert := &Result{TLS: &TLSResult{Addr: "a:443", DaysLeft: 5, Warn: true, NotAfter: time.Now().Add(120 * time.Hour)},
		TCP: []*TCPResult{{Addr: "nas.lan:445", Error: "connection refused"}}}
	p = keys(Probes(cert))
	if p["tls"].State != Warn || p["tcp:nas.lan:445"].Short != "TCP 445" || p["tcp:nas.lan:445"].State != Fail {
		t.Fatalf("cert/tcp %+v", p)
	}
}

func TestAdvanceTracksSinceAndLastOK(t *testing.T) {
	ps := &history.ProbeState{}
	steps := []struct {
		state   string
		at      int64
		changed bool
	}{{OK, 1000, true}, {OK, 2000, false}, {Fail, 3000, true}, {Fail, 4000, false}, {NA, 5000, true}}
	for _, s := range steps {
		if got := advance(ps, s.state, "boom", s.at); got != s.changed {
			t.Fatalf("at %d changed=%v", s.at, got)
		}
	}
	if ps.FirstSeen != 1000 || ps.Since != 5000 || ps.Prev != Fail || ps.LastOK != 2000 || ps.LastFail != 4000 || ps.LastError != "boom" || ps.Streak != 1 {
		t.Fatalf("%+v", ps)
	}
}

// The monitor records state, and a restart restores "since" rather than
// starting the clock again.
func TestMonitorPersistsProbeState(t *testing.T) {
	db, err := history.Open(filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := &config.Config{Groups: []config.Group{{Name: "g", Items: []config.Item{{ID: "nas", Name: "NAS", URL: "http://10.0.0.5", Check: &config.Check{}}}}}}
	m := NewMonitor(db)
	m.Apply(cfg)

	t0 := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
	check := func(m *Monitor, at time.Time, ok bool) {
		r := &Result{CheckedAt: at, Status: Up, HTTP: &HTTPResult{URL: "http://10.0.0.5", Code: 200, OK: true, Ms: 5}}
		if !ok {
			r.Status, r.Reason, r.HTTP = Down, "HTTP timeout", &HTTPResult{URL: "http://10.0.0.5", Error: "timeout"}
		}
		m.mu.Lock()
		st := m.services["nas"]
		rec := m.observe(st, r)
		m.mu.Unlock()
		if err := db.Record(rec); err != nil {
			t.Fatal(err)
		}
	}
	check(m, t0, true)
	check(m, t0.Add(time.Minute), false)
	check(m, t0.Add(2*time.Minute), false)

	m2 := NewMonitor(db)
	m2.Apply(cfg)
	st, _ := m2.Get("nas")
	if st.Overall == nil || st.Overall.State != "down" || st.Overall.Since != t0.Add(time.Minute).UnixMilli() || st.Overall.LastOK != t0.UnixMilli() {
		t.Fatalf("overall after restart %+v", st.Overall)
	}
	if len(st.Probes) != 1 || st.Probes[0].Streak != 2 || st.Probes[0].LastError == "" || len(st.History) != 3 {
		t.Fatalf("probes after restart %+v history %d", st.Probes, len(st.History))
	}
	d, err := m2.ProbeDetail("nas", "http")
	if err != nil || len(d.Events) != 2 || len(d.Series) != 3 || d.Uptime[0].Checks != 3 {
		t.Fatalf("detail %+v %v", d, err)
	}
}

func TestCleanErr(t *testing.T) {
	cases := map[error]string{
		&url.Error{Op: "Get", URL: "https://x", Err: &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)}}:      "connection reset by peer",
		&url.Error{Op: "Get", URL: "https://x", Err: &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}}: "connection refused",
		&url.Error{Op: "Get", URL: "https://x", Err: errors.New("stopped after 5 redirects")}:                                                        "stopped after 5 redirects",
	}
	for err, want := range cases {
		if got := cleanErr(err); got != want {
			t.Errorf("cleanErr(%v) = %q, want %q", err, got, want)
		}
	}
}

// A name with several addresses, one of which is the configured IP, is the
// same machine: one ping probe, not a second one aimed at another address.
func TestNameResolvingToConfiguredIPPingsOnce(t *testing.T) {
	p := NewProber(&config.Config{})
	r := p.Run(t.Context(), Target{Host: "localhost", IP: "127.0.0.1", Ping: true})
	if r.DNS == nil || !r.DNS.OK {
		t.Skip("localhost does not resolve here")
	}
	if r.PingHost == nil || r.PingHost.Addr != "127.0.0.1" {
		t.Fatalf("name ping should reuse the IP ping, got %+v (dns %v)", r.PingHost, r.DNS.Addrs)
	}
	n := 0
	for _, pr := range Probes(r) {
		if strings.HasPrefix(pr.Key, "ping") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("want one ping probe, got %d: %+v", n, Probes(r))
	}
}
