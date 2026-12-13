package check

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"beacon/internal/config"
	"beacon/internal/history"
)

// historyLen is how many recent checks are kept in memory for the cards.
const historyLen = 90

type Point = history.Point

type State struct {
	ID      string      `json:"id"`
	Name    string      `json:"name"`
	Last    *Result     `json:"last,omitempty"`
	History []Point     `json:"history"`
	Overall *ProbeView  `json:"overall,omitempty"` // the status itself: since when, last up, last down
	Probes  []ProbeView `json:"probes,omitempty"`
	// Uptime over the in-memory history, 0..100; degraded counts as up.
	Uptime float64 `json:"uptime"`

	target    Target
	targetKey string
	interval  time.Duration
	next      time.Time
	running   bool
	tracked   map[string]*history.ProbeState // by probe key, plus "status"

	// alerting: a change must hold for two checks before it is announced
	announced Status
	pending   Status
	pendingN  int
	certAlert bool
}

type Monitor struct {
	db *history.DB // nil: no persistence (tests, one-off CLI checks)

	mu       sync.Mutex
	cfg      *config.Config
	prober   *Prober
	services map[string]*State
	kick     chan struct{}
}

// NewMonitor creates a monitor. With a database, probe state and recent
// history are restored from it.
func NewMonitor(db *history.DB) *Monitor {
	m := &Monitor{
		db:       db,
		services: map[string]*State{},
		kick:     make(chan struct{}, 1),
	}
	if db != nil {
		m.load()
	}
	return m
}

// Apply reconciles the monitored set with a new config. Services whose
// probe targets changed are re-checked right away.
func (m *Monitor) Apply(cfg *config.Config) {
	m.mu.Lock()
	m.cfg = cfg
	m.prober = NewProber(cfg)
	keep := map[string]bool{}
	var changed []string
	for _, it := range cfg.Items() {
		if it.Check == nil {
			continue
		}
		keep[it.ID] = true
		t := TargetFor(it)
		key := fmt.Sprintf("%+v", t)
		interval := cfg.Interval()
		if it.Check.Interval > 0 {
			interval = it.Check.Interval.D()
		}
		st, ok := m.services[it.ID]
		if !ok {
			st = newState(it.ID)
			m.services[it.ID] = st
		}
		st.Name, st.interval = it.Name, interval
		if st.targetKey != key {
			if st.targetKey != "" {
				changed = append(changed, it.ID)
			}
			st.target, st.targetKey = t, key
			st.next = time.Time{}
		}
	}
	var gone []string
	for id := range m.services {
		if !keep[id] {
			delete(m.services, id)
			gone = append(gone, id)
		}
	}
	m.mu.Unlock()

	if m.db != nil {
		now := time.Now().UnixMilli()
		for _, id := range changed {
			// Marks the timeline: what came before was measured differently.
			m.dbErr("event", m.db.AddEvent(id, history.Event{Key: "config", T: now, To: "changed", Detail: "check settings changed"}))
		}
		for _, id := range gone {
			m.dbErr("forget", m.db.Forget(id))
		}
	}
	m.poke()
}

func newState(id string) *State {
	return &State{ID: id, announced: Unknown, tracked: map[string]*history.ProbeState{}}
}

func (m *Monitor) poke() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// Run schedules checks until ctx is done, at most 16 in flight.
func (m *Monitor) Run(ctx context.Context) {
	sem := make(chan struct{}, 16)
	tick := time.NewTicker(time.Second)
	purge := time.NewTicker(time.Hour)
	defer tick.Stop()
	defer purge.Stop()
	m.purge(ctx)
	for {
		select {
		case <-ctx.Done():
			for range cap(sem) { // let in-flight checks finish recording
				sem <- struct{}{}
			}
			return
		case <-purge.C:
			m.purge(ctx)
		case <-m.kick:
		case <-tick.C:
		}
		now := time.Now()
		m.mu.Lock()
		var due []*State
		for _, st := range m.services {
			if !st.running && !now.Before(st.next) {
				st.running = true
				due = append(due, st)
			}
		}
		prober := m.prober
		m.mu.Unlock()
		for _, st := range due {
			sem <- struct{}{}
			go func() {
				defer func() { <-sem }()
				m.runOne(ctx, prober, st)
			}()
		}
	}
}

func (m *Monitor) purge(ctx context.Context) {
	if m.db == nil {
		return
	}
	m.mu.Lock()
	days := config.DefaultHistoryDays
	if m.cfg != nil {
		days = m.cfg.HistoryDays()
	}
	m.mu.Unlock()
	n, err := m.db.Purge(ctx, time.Now().AddDate(0, 0, -days))
	m.dbErr("purge", err)
	if n > 0 {
		slog.Info("purged old history", "rows", n, "older_than_days", days)
	}
}

func (m *Monitor) dbErr(op string, err error) {
	if err != nil {
		slog.Warn("history database", "op", op, "err", err)
	}
}

func (m *Monitor) runOne(ctx context.Context, p *Prober, st *State) {
	m.mu.Lock()
	t := st.target
	m.mu.Unlock()
	res := p.Run(ctx, t)

	m.mu.Lock()
	st.running = false
	if ctx.Err() != nil {
		m.mu.Unlock()
		return // shutting down: a cancelled check says nothing about the service
	}
	// Spread checks out a little so they don't all fire on the same second.
	st.next = time.Now().Add(st.interval + time.Duration(len(st.ID)%7)*time.Second)
	if fmt.Sprintf("%+v", st.target) != fmt.Sprintf("%+v", t) || m.services[st.ID] != st {
		m.mu.Unlock()
		return // config changed mid-check; drop the stale result
	}
	rec := m.observe(st, res)
	alerts := m.alerts(st, res)
	rec.Meta.Announced, rec.Meta.CertAlert = string(st.announced), st.certAlert
	notify := m.cfg.Notify
	m.mu.Unlock()

	if m.db != nil {
		m.dbErr("record", m.db.Record(rec))
	}
	for _, a := range alerts {
		go send(notify, a)
	}
}

// observe folds a result into the service's state and returns what to
// persist. Must be called with m.mu held.
func (m *Monitor) observe(st *State, res *Result) history.Record {
	now := res.CheckedAt.UnixMilli()
	rec := history.Record{Item: st.ID, T: res.CheckedAt, Status: string(res.Status), Samples: map[string]history.Sample{}}

	track := func(key, state, detail string) *history.ProbeState {
		ps := st.tracked[key]
		if ps == nil {
			ps = &history.ProbeState{Item: st.ID, Key: key}
			st.tracked[key] = ps
		}
		prev := ps.State
		if advance(ps, state, detail, now) {
			ev := history.Event{Key: key, T: now, From: prev, To: state}
			if !good(state) {
				ev.Detail = detail
			}
			rec.Events = append(rec.Events, ev)
		}
		rec.States = append(rec.States, *ps)
		return ps
	}

	probes := Probes(res)
	views := make([]ProbeView, 0, len(probes))
	seen := map[string]bool{"status": true}
	for _, p := range probes {
		seen[p.Key] = true
		v := view(p, track(p.Key, p.State, p.Detail))
		views = append(views, v)
		rec.Samples[p.Key] = v.sample()
	}
	for k := range st.tracked {
		if !seen[k] {
			delete(st.tracked, k)
			rec.Drop = append(rec.Drop, k)
		}
	}
	ov := view(overallProbe(res), track("status", string(res.Status), res.Reason))
	st.Overall = &ov
	st.Probes = views
	st.Last = res

	rec.Meta.Last, _ = json.Marshal(res)
	rec.Ms = primaryMs(res)
	st.History = append(st.History, Point{T: res.CheckedAt.Unix(), S: string(res.Status), Ms: rec.Ms})
	if len(st.History) > historyLen {
		st.History = st.History[len(st.History)-historyLen:]
	}
	st.Uptime = uptime(st.History)
	return rec
}

func primaryMs(res *Result) float64 {
	switch {
	case res.HTTP != nil:
		return res.HTTP.Ms
	case res.PingIP != nil:
		return res.PingIP.RTTms
	case res.PingHost != nil:
		return res.PingHost.RTTms
	case len(res.TCP) > 0:
		return res.TCP[0].Ms
	}
	return 0
}

func uptime(h []Point) float64 {
	if len(h) == 0 {
		return 0
	}
	up := 0
	for _, p := range h {
		if p.S != string(Down) {
			up++
		}
	}
	return float64(up) * 100 / float64(len(h))
}

type alert struct {
	Event    string `json:"event"` // status | certificate
	Service  string `json:"service"`
	ID       string `json:"id"`
	Status   Status `json:"status"`
	Previous Status `json:"previous,omitempty"`
	Message  string `json:"message"`
	Time     string `json:"time"`
}

// alerts must be called with m.mu held.
func (m *Monitor) alerts(st *State, res *Result) []alert {
	var out []alert
	now := time.Now().UTC().Format(time.RFC3339)
	if res.Status == st.pending {
		st.pendingN++
	} else {
		st.pending, st.pendingN = res.Status, 1
	}
	if st.pendingN >= 2 && st.pending != st.announced {
		prev := st.announced
		st.announced = st.pending
		// Don't announce the first observation after startup as a change.
		if prev != Unknown {
			msg := fmt.Sprintf("%s is %s", st.Name, st.pending)
			if res.Reason != "" {
				msg += ": " + res.Reason
			}
			out = append(out, alert{Event: "status", Service: st.Name, ID: st.ID, Status: st.pending, Previous: prev, Message: msg, Time: now})
		}
	}
	if res.TLS != nil && res.TLS.Error == "" {
		if res.TLS.Warn && !st.certAlert {
			st.certAlert = true
			out = append(out, alert{Event: "certificate", Service: st.Name, ID: st.ID, Status: res.Status,
				Message: fmt.Sprintf("%s: TLS certificate expires %s (%d days)", st.Name, res.TLS.NotAfter.Format("2006-01-02"), res.TLS.DaysLeft), Time: now})
		} else if !res.TLS.Warn {
			st.certAlert = false
		}
	}
	return out
}

func send(n config.Notify, a alert) {
	if n.WebhookURL == "" {
		return
	}
	if err := Send(n, a.Message, a); err != nil {
		slog.Warn("notification failed", "err", err)
	}
}

// Send delivers one notification. body is used for the json format.
func Send(n config.Notify, message string, body any) error {
	var req *http.Request
	var err error
	if n.Format == "json" {
		b, _ := json.Marshal(body)
		req, err = http.NewRequest(http.MethodPost, n.WebhookURL, bytes.NewReader(b))
		if err == nil {
			req.Header.Set("Content-Type", "application/json")
		}
	} else {
		req, err = http.NewRequest(http.MethodPost, n.WebhookURL, bytes.NewBufferString(message))
		if err == nil {
			req.Header.Set("Title", "beacon")
			req.Header.Set("Tags", "satellite")
		}
	}
	if err != nil {
		return err
	}
	c := &http.Client{Timeout: 10 * time.Second}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("webhook returned %s", resp.Status)
	}
	return nil
}

// CheckNow runs a service's check immediately and returns the result.
func (m *Monitor) CheckNow(ctx context.Context, id string) (*State, bool) {
	m.mu.Lock()
	st, ok := m.services[id]
	if !ok {
		m.mu.Unlock()
		return nil, false
	}
	if st.running || (st.Last != nil && time.Since(st.Last.CheckedAt) < 5*time.Second) {
		m.mu.Unlock()
		return m.Get(id)
	}
	st.running = true
	p := m.prober
	m.mu.Unlock()
	m.runOne(ctx, p, st)
	return m.Get(id)
}

func (m *Monitor) Get(id string) (*State, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.services[id]
	if !ok {
		return nil, false
	}
	return st.copy(), true
}

func (st *State) copy() *State {
	cp := *st
	cp.History = append([]Point(nil), st.History...)
	cp.Probes = append([]ProbeView(nil), st.Probes...)
	cp.tracked = nil
	return &cp
}

// All returns a copy of every service's state.
func (m *Monitor) All() map[string]*State {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]*State, len(m.services))
	for id, st := range m.services {
		out[id] = st.copy()
	}
	return out
}

// --- details for troubleshooting ------------------------------------------

// Window is uptime over a period; Pct is nil when there were no checks.
type Window struct {
	Label  string   `json:"label"`
	Checks int      `json:"checks"`
	Pct    *float64 `json:"pct"`
}

var windows = []struct {
	label string
	d     time.Duration
}{{"24h", 24 * time.Hour}, {"7d", 7 * 24 * time.Hour}, {"30d", 30 * 24 * time.Hour}}

func (m *Monitor) uptimeWindows(id, key string) []Window {
	out := make([]Window, 0, len(windows))
	for _, w := range windows {
		good, total, err := m.db.Uptime(id, key, time.Now().Add(-w.d))
		m.dbErr("uptime", err)
		win := Window{Label: w.label, Checks: total}
		if total > 0 {
			pct := float64(good) * 100 / float64(total)
			win.Pct = &pct
		}
		out = append(out, win)
	}
	return out
}

type ServiceDetail struct {
	State  *State          `json:"state"`
	Uptime []Window        `json:"uptime"`
	Events []history.Event `json:"events"`
}

// Detail returns a service's state with long-range uptime and its recent
// changes.
func (m *Monitor) Detail(id string) (*ServiceDetail, error) {
	st, ok := m.Get(id)
	if !ok {
		return nil, errNotMonitored
	}
	d := &ServiceDetail{State: st, Uptime: []Window{}, Events: []history.Event{}}
	if m.db == nil {
		return d, nil
	}
	d.Uptime = m.uptimeWindows(id, "status")
	ev, err := m.db.Events(id, "", 50)
	m.dbErr("events", err)
	if ev != nil {
		d.Events = ev
	}
	return d, nil
}

type ProbeDetail struct {
	Probe  ProbeView             `json:"probe"`
	Uptime []Window              `json:"uptime"`
	Events []history.Event       `json:"events"`
	Series []history.SeriesPoint `json:"series"`
}

// ProbeDetail returns one probe's state, uptime, changes and recent values.
// Key "status" is the overall status.
func (m *Monitor) ProbeDetail(id, key string) (*ProbeDetail, error) {
	st, ok := m.Get(id)
	if !ok {
		return nil, errNotMonitored
	}
	var view *ProbeView
	if key == "status" {
		view = st.Overall
	}
	for i := range st.Probes {
		if st.Probes[i].Key == key {
			view = &st.Probes[i]
		}
	}
	if view == nil {
		return nil, fmt.Errorf("%s has no probe %q (yet)", id, key)
	}
	d := &ProbeDetail{Probe: *view, Uptime: []Window{}, Events: []history.Event{}, Series: []history.SeriesPoint{}}
	if m.db == nil {
		return d, nil
	}
	d.Uptime = m.uptimeWindows(id, key)
	var err error
	if d.Events, err = m.db.Events(id, key, 25); err != nil {
		m.dbErr("events", err)
		d.Events = []history.Event{}
	}
	if key == "status" {
		pts, err := m.db.Recent(id, 90)
		m.dbErr("recent", err)
		for _, p := range pts {
			d.Series = append(d.Series, history.SeriesPoint{T: p.T, S: p.S, V: p.Ms})
		}
	} else if d.Series, err = m.db.Series(id, key, 90); err != nil {
		m.dbErr("series", err)
		d.Series = []history.SeriesPoint{}
	}
	return d, nil
}

var errNotMonitored = fmt.Errorf("no such monitored service")

// IsNotMonitored reports whether err means the service isn't monitored.
func IsNotMonitored(err error) bool { return err == errNotMonitored }

// --- persistence: state survives restarts ---------------------------------

func (m *Monitor) load() {
	states, items, err := m.db.Load()
	if err != nil {
		slog.Warn("load history", "err", err)
		return
	}
	for id, it := range items {
		st := newState(id)
		if it.Announced != "" {
			st.announced = Status(it.Announced)
			st.pending, st.pendingN = st.announced, 2
		}
		st.certAlert = it.CertAlert
		if len(it.Last) > 0 {
			var r Result
			if json.Unmarshal(it.Last, &r) == nil {
				st.Last = &r
			}
		}
		if s := states[id]; s != nil {
			st.tracked = s
		}
		if pts, err := m.db.Recent(id, historyLen); err == nil {
			st.History = pts
			st.Uptime = uptime(pts)
		}
		st.rebuildViews()
		m.services[id] = st
	}
}

// rebuildViews recreates the probe views from the restored last result and
// tracked state, so cards are complete right after a restart.
func (st *State) rebuildViews() {
	st.Probes = nil
	for _, p := range Probes(st.Last) {
		st.Probes = append(st.Probes, view(p, st.tracked[p.Key]))
	}
	if st.Last != nil {
		ov := view(overallProbe(st.Last), st.tracked["status"])
		st.Overall = &ov
	}
}

func overallProbe(r *Result) Probe {
	return Probe{Key: "status", Label: "Status", State: string(r.Status), Detail: r.Reason}
}
