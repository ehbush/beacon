package check

import (
	"fmt"
	"strconv"
	"strings"

	"beacon/internal/history"
)

// Probe states.
const (
	OK   = "ok"
	Warn = "warn"
	Fail = "fail"
	NA   = "na" // could not run here (e.g. ICMP not permitted)
)

// Probe is one line of a check: what the card shows as a badge, and the key
// its state and history are tracked under.
type Probe struct {
	Key    string  `json:"key"`   // dns, ping_ip, ping_host, http, tls, tcp:<addr>
	Label  string  `json:"label"` // "Ping (IP)"
	Short  string  `json:"short"` // badge text: "Ping 3 ms"
	State  string  `json:"state"`
	Value  float64 `json:"value,omitempty"` // ms, or days left for tls
	Detail string  `json:"detail,omitempty"`
}

// ProbeView is a probe plus how long it has been that way. Times are unix ms.
type ProbeView struct {
	Probe
	Prev      string `json:"prev,omitempty"`
	Since     int64  `json:"since,omitempty"`
	FirstSeen int64  `json:"first_seen,omitempty"`
	LastOK    int64  `json:"last_ok,omitempty"`
	LastFail  int64  `json:"last_fail,omitempty"`
	LastError string `json:"last_error,omitempty"`
	Streak    int    `json:"streak,omitempty"`
}

func view(p Probe, ps *history.ProbeState) ProbeView {
	v := ProbeView{Probe: p}
	if ps != nil {
		v.Prev, v.Since, v.FirstSeen = ps.Prev, ps.Since, ps.FirstSeen
		v.LastOK, v.LastFail, v.LastError, v.Streak = ps.LastOK, ps.LastFail, ps.LastError, ps.Streak
	}
	return v
}

func (p *ProbeView) sample() history.Sample { return history.Sample{State: p.State, Value: p.Value} }

// Probes breaks a result into its individual probes, in display order.
func Probes(r *Result) []Probe {
	if r == nil {
		return nil
	}
	var out []Probe
	add := func(p Probe) { out = append(out, p) }

	if d := r.DNS; d != nil {
		p := Probe{Key: "dns", Label: "DNS", Value: d.Ms}
		switch {
		case !d.OK:
			p.State, p.Short, p.Detail = Fail, "DNS", d.Host+": "+d.Error
		case d.Matches != nil && !*d.Matches:
			p.State, p.Short = Warn, "DNS ≠ IP"
			p.Detail = fmt.Sprintf("%s resolves to %s, not the expected IP", d.Host, strings.Join(d.Addrs, ", "))
		default:
			p.State, p.Short, p.Detail = OK, "DNS", d.Host+" → "+strings.Join(d.Addrs, ", ")
		}
		add(p)
	}

	// When the name resolves to the configured IP the two pings are the same
	// packet; show one. When they differ, both matter.
	sameAddr := r.PingIP != nil && r.PingHost != nil && r.PingHost.Addr == r.PingIP.Addr
	both := r.PingIP != nil && r.PingHost != nil && !sameAddr
	pingProbe := func(key, label, short string, pr *PingResult) {
		p := Probe{Key: key, Label: label, Value: pr.RTTms}
		target := pr.Addr
		if pr.Target != pr.Addr {
			target = pr.Target + " (" + pr.Addr + ")"
		}
		switch {
		case strings.Contains(pr.Error, "not permitted"):
			p.State, p.Short, p.Detail, p.Value = NA, short+" n/a", pr.Error, 0
		case pr.OK:
			p.State, p.Short = OK, short+" "+fmtMs(pr.RTTms)
			p.Detail = fmt.Sprintf("%s replied, %.0f%% loss", target, pr.Loss)
		default:
			p.State, p.Short, p.Detail = Fail, short, target+": "+firstNonEmpty(pr.Error, "no reply")
		}
		add(p)
	}
	if r.PingIP != nil {
		if both {
			pingProbe("ping_ip", "Ping (IP)", "Ping IP", r.PingIP)
		} else {
			pingProbe("ping_ip", "Ping", "Ping", r.PingIP)
		}
	}
	if r.PingHost != nil && !sameAddr {
		if both {
			pingProbe("ping_host", "Ping (DNS name)", "Ping DNS", r.PingHost)
		} else {
			pingProbe("ping_host", "Ping", "Ping", r.PingHost)
		}
	}

	if x := r.HTTP; x != nil {
		p := Probe{Key: "http", Label: "HTTP", Value: x.Ms}
		code := ""
		if x.Code != 0 {
			code = strconv.Itoa(x.Code)
		}
		if x.OK {
			p.State, p.Short, p.Detail = OK, code+" · "+fmtMs(x.Ms), x.URL+" returned "+code
		} else {
			p.State, p.Short = Fail, firstNonEmpty(code, "HTTP")
			p.Detail = x.URL + ": " + firstNonEmpty(x.Error, "unexpected status "+code)
		}
		add(p)
	}

	if t := r.TLS; t != nil {
		p := Probe{Key: "tls", Label: "TLS certificate"}
		switch {
		case t.Error != "":
			p.State, p.Short, p.Detail = Fail, "TLS", t.Addr+": "+t.Error
		default:
			p.Value = float64(t.DaysLeft)
			p.Short = fmt.Sprintf("TLS %dd", t.DaysLeft)
			p.Detail = "expires " + t.NotAfter.Format("2006-01-02")
			switch {
			case t.DaysLeft < 0:
				p.State, p.Short, p.Detail = Fail, "TLS expired", "expired "+t.NotAfter.Format("2006-01-02")
			case t.Warn:
				p.State = Warn
				p.Detail = fmt.Sprintf("expires in %d days (%s)", t.DaysLeft, t.NotAfter.Format("2006-01-02"))
			default:
				// An untrusted cert is reported but not alarming here: the HTTP
				// probe decides whether it is a failure (see insecure).
				p.State = OK
			}
			if !t.Verified {
				p.Detail += "; untrusted: " + t.VerifyError
			}
		}
		add(p)
	}

	for _, t := range r.TCP {
		port := t.Addr
		if i := strings.LastIndex(t.Addr, ":"); i >= 0 {
			port = t.Addr[i+1:]
		}
		p := Probe{Key: "tcp:" + t.Addr, Label: "TCP " + t.Addr, Value: t.Ms}
		if t.OK {
			p.State, p.Short, p.Detail = OK, "TCP "+port, t.Addr+" open"
		} else {
			p.State, p.Short, p.Detail = Fail, "TCP "+port, t.Addr+": "+t.Error
		}
		add(p)
	}
	return out
}

// good and bad classify both probe states and overall statuses.
func good(state string) bool { return state == OK || state == string(Up) }
func bad(state string) bool  { return state != NA && !good(state) }

// advance moves a probe's tracked state forward by one observation and
// reports whether the state changed (including the first observation).
func advance(ps *history.ProbeState, state, detail string, now int64) bool {
	changed := false
	switch {
	case ps.State == "":
		ps.State, ps.Since, ps.FirstSeen, ps.Streak = state, now, now, 1
		changed = true
	case ps.State != state:
		ps.Prev, ps.State, ps.Since, ps.Streak = ps.State, state, now, 1
		changed = true
	default:
		ps.Streak++
	}
	if good(state) {
		ps.LastOK = now
	} else if bad(state) {
		ps.LastFail, ps.LastError = now, detail
	}
	ps.LastChecked = now
	return changed
}

func fmtMs(v float64) string {
	switch {
	case v < 1:
		return "<1 ms"
	case v < 1000:
		return strconv.Itoa(int(v+0.5)) + " ms"
	default:
		return strconv.FormatFloat(v/1000, 'f', 1, 64) + " s"
	}
}
