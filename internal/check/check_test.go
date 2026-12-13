package check

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"beacon/internal/config"
)

func TestTargetFor(t *testing.T) {
	it := &config.Item{URL: "https://pve.lan:8006/", Check: &config.Check{IP: "10.0.0.5", TCP: []string{"22", "nas.lan:445"}}}
	tg := TargetFor(it)
	if tg.HTTPURL != "https://pve.lan:8006/" || tg.Host != "pve.lan" || tg.IP != "10.0.0.5" || !tg.Ping {
		t.Fatalf("%+v", tg)
	}
	if strings.Join(tg.TCP, ",") != "pve.lan:22,nas.lan:445" {
		t.Fatalf("tcp = %v", tg.TCP)
	}

	ipURL := TargetFor(&config.Item{URL: "http://10.0.0.9:9000", Check: &config.Check{NoPing: true}})
	if ipURL.Host != "" || ipURL.IP != "10.0.0.9" || ipURL.Ping {
		t.Fatalf("ip url: %+v", ipURL)
	}

	none := TargetFor(&config.Item{URL: "ssh://box", Check: &config.Check{URL: "none"}})
	if none.HTTPURL != "" || none.Host != "box" {
		t.Fatalf("none: %+v", none)
	}
}

func TestEvaluate(t *testing.T) {
	f := false
	cases := []struct {
		name string
		r    Result
		want Status
	}{
		{"http ok", Result{HTTP: &HTTPResult{OK: true}}, Up},
		{"http down", Result{HTTP: &HTTPResult{OK: false, Error: "timeout"}, PingIP: &PingResult{OK: true}}, Down},
		{"ping fails but http ok", Result{HTTP: &HTTPResult{OK: true}, PingIP: &PingResult{Target: "x", Error: "no reply"}}, Degraded},
		{"ping not permitted is ignored", Result{HTTP: &HTTPResult{OK: true}, PingIP: &PingResult{Error: "ping not permitted in this environment"}}, Up},
		{"dns drift", Result{HTTP: &HTTPResult{OK: true}, DNS: &DNSResult{OK: true, Addrs: []string{"1.2.3.4"}, Matches: &f}}, Degraded},
		{"cert expiring", Result{HTTP: &HTTPResult{OK: true}, TLS: &TLSResult{DaysLeft: 3, Warn: true}}, Degraded},
		{"ping only, down", Result{PingIP: &PingResult{Error: "no reply"}}, Down},
		{"tcp primary", Result{TCP: []*TCPResult{{Addr: "a:22", OK: true}, {Addr: "a:23"}}}, Down},
	}
	for _, c := range cases {
		if got, why := evaluate(&c.r); got != c.want {
			t.Errorf("%s: got %s (%s), want %s", c.name, got, why, c.want)
		}
	}
}

func TestProbesAgainstLocalTLSServer(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte("ok"))
	}))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "https://"))

	cfg := &config.Config{}
	p := NewProber(cfg)
	ctx := context.Background()

	// Self-signed: the strict probe fails, the insecure one passes, and the
	// certificate is reported either way.
	strict := p.Run(ctx, Target{HTTPURL: srv.URL, TCP: []string{"127.0.0.1:" + port}})
	if strict.Status != Down || strict.TLS == nil || strict.TLS.Verified || strict.TLS.DaysLeft < 1 {
		t.Fatalf("strict: %+v tls=%+v", strict, strict.TLS)
	}
	loose := p.Run(ctx, Target{HTTPURL: srv.URL, Insecure: true, TCP: []string{"127.0.0.1:" + port}})
	if loose.HTTP == nil || !loose.HTTP.OK || loose.HTTP.Code != 200 || len(loose.TCP) != 1 || !loose.TCP[0].OK {
		t.Fatalf("insecure: %+v http=%+v", loose, loose.HTTP)
	}
	if loose.Status == Down {
		t.Fatalf("insecure probe should not be down: %s", loose.Reason)
	}

	missing := p.Run(ctx, Target{HTTPURL: srv.URL + "/missing", Insecure: true})
	if missing.Status != Down || missing.HTTP.Code != 404 {
		t.Fatalf("404 should be down: %+v", missing.HTTP)
	}
	accepted := p.Run(ctx, Target{HTTPURL: srv.URL + "/missing", Insecure: true, ExpectStatus: []int{404}})
	if !accepted.HTTP.OK {
		t.Fatal("expect_status 404 should pass")
	}

	closed := p.Run(ctx, Target{TCP: []string{"127.0.0.1:1"}})
	if closed.Status != Down {
		t.Fatalf("closed port: %+v", closed)
	}
}

func TestAlertsNeedTwoChecks(t *testing.T) {
	m := NewMonitor(nil)
	st := &State{ID: "x", Name: "X", announced: Unknown}
	up, down := &Result{Status: Up}, &Result{Status: Down, Reason: "timeout"}
	var got []alert
	for _, r := range []*Result{up, up, down, up, down, down, down, up, up} {
		got = append(got, m.alerts(st, r)...)
	}
	// First stable "up" is not announced; the one-off blip is ignored;
	// then down (held twice) and recovery.
	if len(got) != 2 || got[0].Status != Down || got[1].Status != Up {
		t.Fatalf("alerts = %+v", got)
	}
}
