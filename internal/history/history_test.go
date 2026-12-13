package history

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func openTemp(t *testing.T) (*DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "beacon.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db, path
}

func TestRecordLoadQuery(t *testing.T) {
	db, path := openTemp(t)
	base := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	tcp := "tcp:10.0.0.5:8443" // dots and colons must survive the JSON path
	for i := range 10 {
		state := "ok"
		if i >= 6 {
			state = "fail"
		}
		at := base.Add(time.Duration(i) * time.Minute)
		rec := Record{
			Item: "nas", T: at, Status: map[string]string{"ok": "up", "fail": "down"}[state], Ms: float64(10 + i),
			Samples: map[string]Sample{"ping_ip": {State: state, Value: 1.25}, tcp: {State: "ok", Value: 3}, "ping_host": {State: "na"}},
			States:  []ProbeState{{Key: "ping_ip", State: state, Since: at.UnixMilli(), Streak: i + 1}},
			Meta:    Item{Announced: "up", CertAlert: true, Last: []byte(`{"status":"up"}`)},
		}
		if i == 6 {
			rec.Events = []Event{{Key: "ping_ip", T: at.UnixMilli(), From: "ok", To: "fail", Detail: "no reply"}}
		}
		if err := db.Record(rec); err != nil {
			t.Fatal(err)
		}
	}

	pts, err := db.Recent("nas", 4)
	if err != nil || len(pts) != 4 || pts[0].Ms != 16 || pts[3].S != "down" {
		t.Fatalf("recent = %+v, %v", pts, err)
	}
	ser, err := db.Series("nas", tcp, 100)
	if err != nil || len(ser) != 10 || ser[0].V != 3 || ser[0].S != "ok" {
		t.Fatalf("series = %+v, %v", ser, err)
	}
	if good, total, err := db.Uptime("nas", "ping_ip", base.Add(-time.Hour)); err != nil || good != 6 || total != 10 {
		t.Fatalf("probe uptime %d/%d %v", good, total, err)
	}
	if _, total, _ := db.Uptime("nas", "ping_host", base.Add(-time.Hour)); total != 0 {
		t.Fatalf("na samples must not count, got %d", total)
	}
	if good, total, _ := db.Uptime("nas", "status", base.Add(-time.Hour)); good != 6 || total != 10 {
		t.Fatalf("status uptime %d/%d", good, total)
	}
	ev, err := db.Events("nas", "ping_ip", 10)
	if err != nil || len(ev) != 1 || ev[0].Detail != "no reply" {
		t.Fatalf("events = %+v %v", ev, err)
	}
	if all, _ := db.AllEvents(10); len(all) != 1 || all[0].Item != "nas" {
		t.Fatalf("all events = %+v", all)
	}

	// Reopening runs no migration twice and restores state.
	db.Close()
	db2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	states, items, err := db2.Load()
	if err != nil {
		t.Fatal(err)
	}
	ps := states["nas"]["ping_ip"]
	if ps == nil || ps.State != "fail" || ps.Streak != 10 || ps.Item != "nas" || ps.Key != "ping_ip" {
		t.Fatalf("state = %+v", ps)
	}
	if it := items["nas"]; it.Announced != "up" || !it.CertAlert || string(it.Last) != `{"status":"up"}` {
		t.Fatalf("item = %+v", it)
	}

	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	if ev, err := ro.Events("nas", "", 5); err != nil || len(ev) != 1 {
		t.Fatalf("read-only events %v %v", ev, err)
	}
	ro.Close()

	if err := db2.Forget("nas"); err != nil {
		t.Fatal(err)
	}
	if states, items, _ := db2.Load(); len(states) != 0 || len(items) != 0 {
		t.Fatal("forget left state behind")
	}
	n, err := db2.Purge(context.Background(), base.Add(5*time.Minute))
	if err != nil || n != 5 {
		t.Fatalf("purge removed %d (%v), want 5 results", n, err)
	}
}

func TestNewerSchemaRefused(t *testing.T) {
	db, path := openTemp(t)
	if _, err := db.db.Exec(`PRAGMA user_version = 99`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := Open(path); err == nil {
		t.Fatal("opening a newer schema should fail rather than guess")
	}
}
