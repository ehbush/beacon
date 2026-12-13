// beacon: a self-hosted homelab start page with service monitoring.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"golang.org/x/term"

	"beacon/internal/check"
	"beacon/internal/config"
	"beacon/internal/history"
	"beacon/internal/server"
	"beacon/web"
)

var version = "dev"

const usage = `beacon: homelab start page and service monitor

Usage: beacon <command> [flags]

Server
  serve                     run the web server (default command)

Shortcuts and services (edit config.yaml; a running server reloads it)
  list [--json]             show groups and items
  add    --group G --name N --url U [item flags]
  edit   <id> [item flags]  change only the flags you pass
  rm     <id>               remove an item
  move   <id> --group G [--pos N]
  group  add|rm|rename <name> [new-name]

Item flags
  --name, --url, --external-url, --icon, --desc
  --check                   monitor it (DNS, ping, HTTP, TLS)
  --no-check                make it a plain link again
  --host H  --ip A  --tcp 22,8443  --check-url U|none
  --expect 200,401  --insecure  --no-ping  --interval 30s

Operations
  check [id]                run checks now and print the results
  log [id] [--probe KEY] [-n 50] [--json]
                            state changes recorded by the server (newest first)
  validate [file]           validate a config file
  history                   list config backups
  rollback <name|N>         restore a backup (N=1 is the most recent)
  passwd                    set the admin password

Global flags (or env)
  --config PATH   BEACON_CONFIG   default ./config.yaml
  --data DIR      BEACON_DATA     default ./data
  --listen ADDR   BEACON_LISTEN   default :8080
`

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))
	args := os.Args[1:]
	cmd := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "serve":
		err = cmdServe(args)
	case "list", "ls":
		err = cmdList(args)
	case "add":
		err = cmdAdd(args)
	case "edit", "set":
		err = cmdEdit(args)
	case "rm", "remove", "delete":
		err = cmdRemove(args)
	case "move", "mv":
		err = cmdMove(args)
	case "group":
		err = cmdGroup(args)
	case "check":
		err = cmdCheck(args)
	case "log", "events":
		err = cmdLog(args)
	case "validate":
		err = cmdValidate(args)
	case "history":
		err = cmdHistory(args)
	case "rollback":
		err = cmdRollback(args)
	case "passwd", "password":
		err = cmdPasswd(args)
	case "version":
		fmt.Println(version)
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// --- shared flags ----------------------------------------------------------

type globals struct {
	config, data, listen string
}

func newFlags(name string) (*flag.FlagSet, *globals) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	g := &globals{}
	fs.StringVar(&g.config, "config", env("BEACON_CONFIG", "config.yaml"), "config file")
	fs.StringVar(&g.data, "data", env("BEACON_DATA", "data"), "data directory")
	fs.StringVar(&g.listen, "listen", env("BEACON_LISTEN", ":8080"), "listen address")
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	return fs, g
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// parse lets a leading positional argument come before the flags:
// `beacon edit plex --url ...`.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		pos, args = append(pos, args[0]), args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	return append(pos, fs.Args()...), nil
}

func openStore(g *globals) (*config.Store, error) { return config.Open(g.config) }

// --- serve -----------------------------------------------------------------

func cmdServe(args []string) error {
	fs, g := newFlags("serve")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if err := os.MkdirAll(g.data, 0o755); err != nil {
		return err
	}
	store, err := openStore(g)
	if err != nil {
		return err
	}
	auth, err := server.NewAuth(g.data)
	if err != nil {
		return err
	}
	if !auth.Enabled() {
		slog.Warn("admin panel is disabled until you set a password: `beacon passwd` (or BEACON_ADMIN_PASSWORD)")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := os.MkdirAll(g.data, 0o755); err != nil {
		return err
	}
	db, err := history.Open(filepath.Join(g.data, "beacon.db"))
	if err != nil {
		return err
	}
	defer db.Close()
	mon := check.NewMonitor(db)
	cfg, _, _ := store.Snapshot()
	mon.Apply(cfg)
	store.Subscribe(mon.Apply)
	go store.Watch(ctx.Done())
	monDone := make(chan struct{})
	go func() { mon.Run(ctx); close(monDone) }()

	static, err := fs_sub()
	if err != nil {
		return err
	}
	srv := &server.Server{Store: store, Monitor: mon, Auth: auth, Icons: server.NewIcons(g.data), Static: static, Version: version}
	hs := &http.Server{
		Addr: g.listen, Handler: srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second,
	}
	errc := make(chan error, 1)
	go func() { errc <- hs.ListenAndServe() }()
	slog.Info("beacon listening", "addr", g.listen, "config", g.config, "data", g.data, "version", version)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	slog.Info("shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	hs.Shutdown(sctx)
	<-monDone // in-flight checks finish (and are discarded)
	return nil
}

func fs_sub() (fs.FS, error) { return fs.Sub(web.Files, "static") }

// --- list ------------------------------------------------------------------

func cmdList(args []string) error {
	fs, g := newFlags("list")
	asJSON := fs.Bool("json", false, "print JSON")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	store, err := openStore(g)
	if err != nil {
		return err
	}
	cfg, _, v := store.Snapshot()
	if *asJSON {
		return json.NewEncoder(os.Stdout).Encode(cfg)
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintf(tw, "GROUP\tID\tNAME\tTYPE\tURL\n")
	for _, gr := range cfg.Groups {
		if len(gr.Items) == 0 {
			fmt.Fprintf(tw, "%s\t-\t(empty)\t\t\n", gr.Name)
		}
		for _, it := range gr.Items {
			kind := "link"
			if it.Check != nil {
				kind = "service"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", gr.Name, it.ID, it.Name, kind, it.URL)
		}
	}
	tw.Flush()
	fmt.Printf("\n%s (version %s)\n", store.Path(), v)
	return nil
}

// --- add / edit ------------------------------------------------------------

type itemFlags struct {
	set                                       map[string]bool
	name, url, ext, icon, desc                string
	host, ip, tcp, checkURL, expect, interval string
	monitor, noMonitor, insecure, noPing      bool
	groupName                                 string
}

func addItemFlags(fs *flag.FlagSet) *itemFlags {
	f := &itemFlags{}
	fs.StringVar(&f.name, "name", "", "display name")
	fs.StringVar(&f.url, "url", "", "link URL")
	fs.StringVar(&f.ext, "external-url", "", "URL used from outside your network")
	fs.StringVar(&f.icon, "icon", "", "icon slug, URL, file:name or emoji")
	fs.StringVar(&f.desc, "desc", "", "description")
	fs.StringVar(&f.host, "host", "", "DNS name to resolve and ping")
	fs.StringVar(&f.ip, "ip", "", "IP to ping and compare with DNS")
	fs.StringVar(&f.tcp, "tcp", "", "comma-separated ports or host:port")
	fs.StringVar(&f.checkURL, "check-url", "", "HTTP URL to probe, or none")
	fs.StringVar(&f.expect, "expect", "", "comma-separated accepted HTTP codes")
	fs.StringVar(&f.interval, "interval", "", "check interval, e.g. 30s")
	fs.BoolVar(&f.monitor, "check", false, "monitor this item")
	fs.BoolVar(&f.noMonitor, "no-check", false, "stop monitoring this item")
	fs.BoolVar(&f.insecure, "insecure", false, "accept invalid TLS in the HTTP probe")
	fs.BoolVar(&f.noPing, "no-ping", false, "skip ICMP ping")
	fs.StringVar(&f.groupName, "group", "", "group name")
	return f
}

func (f *itemFlags) collect(fs *flag.FlagSet) {
	f.set = map[string]bool{}
	fs.Visit(func(fl *flag.Flag) { f.set[fl.Name] = true })
}

func (f *itemFlags) apply(it *config.Item) error {
	if f.set["name"] {
		it.Name = f.name
	}
	if f.set["url"] {
		it.URL = f.url
	}
	if f.set["external-url"] {
		it.ExternalURL = f.ext
	}
	if f.set["icon"] {
		it.Icon = f.icon
	}
	if f.set["desc"] {
		it.Description = f.desc
	}
	checkFlags := []string{"host", "ip", "tcp", "check-url", "expect", "insecure", "no-ping", "interval"}
	wantsCheck := f.monitor
	for _, k := range checkFlags {
		wantsCheck = wantsCheck || f.set[k]
	}
	if f.noMonitor {
		it.Check = nil
		return nil
	}
	if !wantsCheck {
		return nil
	}
	if it.Check == nil {
		it.Check = &config.Check{}
	}
	c := it.Check
	if f.set["host"] {
		c.Host = f.host
	}
	if f.set["ip"] {
		c.IP = f.ip
	}
	if f.set["tcp"] {
		c.TCP = splitList(f.tcp)
	}
	if f.set["check-url"] {
		c.URL = f.checkURL
	}
	if f.set["expect"] {
		c.ExpectStatus = nil
		for _, s := range splitList(f.expect) {
			n, err := strconv.Atoi(s)
			if err != nil {
				return fmt.Errorf("--expect: %q is not a number", s)
			}
			c.ExpectStatus = append(c.ExpectStatus, n)
		}
	}
	if f.set["insecure"] {
		c.Insecure = f.insecure
	}
	if f.set["no-ping"] {
		c.NoPing = f.noPing
	}
	if f.set["interval"] {
		var d config.Duration
		if err := d.UnmarshalJSON([]byte(strconv.Quote(f.interval))); err != nil {
			return err
		}
		c.Interval = d
	}
	return nil
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func cmdAdd(args []string) error {
	fs, g := newFlags("add")
	f := addItemFlags(fs)
	if _, err := parse(fs, args); err != nil {
		return err
	}
	f.collect(fs)
	if f.name == "" || f.url == "" || f.groupName == "" {
		return errors.New("add needs --group, --name and --url")
	}
	store, err := openStore(g)
	if err != nil {
		return err
	}
	var id string
	_, err = store.Update("", func(c *config.Config) error {
		var it config.Item
		if err := f.apply(&it); err != nil {
			return err
		}
		gi := findGroup(c, f.groupName)
		if gi < 0 {
			c.Groups = append(c.Groups, config.Group{Name: f.groupName})
			gi = len(c.Groups) - 1
		}
		c.Groups[gi].Items = append(c.Groups[gi].Items, it)
		c.Normalize()
		items := c.Groups[gi].Items
		id = items[len(items)-1].ID
		return nil
	})
	if err != nil {
		return err
	}
	fmt.Printf("added %s to %s\n", id, f.groupName)
	return nil
}

func cmdEdit(args []string) error {
	fs, g := newFlags("edit")
	f := addItemFlags(fs)
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	f.collect(fs)
	if len(pos) != 1 {
		return errors.New("usage: beacon edit <id> [flags]")
	}
	store, err := openStore(g)
	if err != nil {
		return err
	}
	_, err = store.Update("", func(c *config.Config) error {
		it := c.Find(pos[0])
		if it == nil {
			return fmt.Errorf("no item with id %q (see `beacon list`)", pos[0])
		}
		if f.set["group"] {
			return errors.New("use `beacon move` to change groups")
		}
		return f.apply(it)
	})
	if err == nil {
		fmt.Println("updated", pos[0])
	}
	return err
}

func cmdRemove(args []string) error {
	fs, g := newFlags("rm")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return errors.New("usage: beacon rm <id> [id...]")
	}
	store, err := openStore(g)
	if err != nil {
		return err
	}
	_, err = store.Update("", func(c *config.Config) error {
		for _, id := range pos {
			if !removeItem(c, id) {
				return fmt.Errorf("no item with id %q", id)
			}
		}
		return nil
	})
	if err == nil {
		fmt.Println("removed", strings.Join(pos, ", "))
	}
	return err
}

func cmdMove(args []string) error {
	fs, g := newFlags("move")
	group := fs.String("group", "", "destination group (created if missing)")
	posN := fs.Int("pos", 0, "1-based position in the group (default: end)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || *group == "" {
		return errors.New("usage: beacon move <id> --group G [--pos N]")
	}
	store, err := openStore(g)
	if err != nil {
		return err
	}
	_, err = store.Update("", func(c *config.Config) error {
		it := c.Find(pos[0])
		if it == nil {
			return fmt.Errorf("no item with id %q", pos[0])
		}
		item := *it
		removeItem(c, pos[0])
		gi := findGroup(c, *group)
		if gi < 0 {
			c.Groups = append(c.Groups, config.Group{Name: *group})
			gi = len(c.Groups) - 1
		}
		items := c.Groups[gi].Items
		at := len(items)
		if *posN > 0 && *posN-1 < at {
			at = *posN - 1
		}
		items = append(items[:at], append([]config.Item{item}, items[at:]...)...)
		c.Groups[gi].Items = items
		return nil
	})
	if err == nil {
		fmt.Printf("moved %s to %s\n", pos[0], *group)
	}
	return err
}

func cmdGroup(args []string) error {
	fs, g := newFlags("group")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 2 {
		return errors.New("usage: beacon group add|rm|rename <name> [new-name]")
	}
	store, err := openStore(g)
	if err != nil {
		return err
	}
	_, err = store.Update("", func(c *config.Config) error {
		gi := findGroup(c, pos[1])
		switch pos[0] {
		case "add":
			if gi >= 0 {
				return fmt.Errorf("group %q exists", pos[1])
			}
			c.Groups = append(c.Groups, config.Group{Name: pos[1]})
		case "rm":
			if gi < 0 {
				return fmt.Errorf("no group %q", pos[1])
			}
			if n := len(c.Groups[gi].Items); n > 0 {
				return fmt.Errorf("group %q has %d items; move or remove them first", pos[1], n)
			}
			c.Groups = append(c.Groups[:gi], c.Groups[gi+1:]...)
		case "rename":
			if gi < 0 || len(pos) < 3 {
				return errors.New("usage: beacon group rename <name> <new-name>")
			}
			c.Groups[gi].Name = pos[2]
		default:
			return fmt.Errorf("unknown group action %q", pos[0])
		}
		return nil
	})
	if err == nil {
		fmt.Println("ok")
	}
	return err
}

func findGroup(c *config.Config, name string) int {
	for i, g := range c.Groups {
		if strings.EqualFold(g.Name, name) {
			return i
		}
	}
	return -1
}

func removeItem(c *config.Config, id string) bool {
	for gi := range c.Groups {
		items := c.Groups[gi].Items
		for ii := range items {
			if items[ii].ID == id {
				c.Groups[gi].Items = append(items[:ii], items[ii+1:]...)
				return true
			}
		}
	}
	return false
}

// --- check -----------------------------------------------------------------

func cmdCheck(args []string) error {
	fs, g := newFlags("check")
	asJSON := fs.Bool("json", false, "print JSON")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	store, err := openStore(g)
	if err != nil {
		return err
	}
	cfg, _, _ := store.Snapshot()
	p := check.NewProber(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var targets []*config.Item
	for _, it := range cfg.Items() {
		if it.Check != nil && (len(pos) == 0 || contains(pos, it.ID)) {
			targets = append(targets, it)
		}
	}
	if len(targets) == 0 {
		return errors.New("no monitored items match")
	}
	type out struct {
		ID     string        `json:"id"`
		Result *check.Result `json:"result"`
	}
	results := make([]out, len(targets))
	done := make(chan struct{})
	for i, it := range targets {
		go func() { results[i] = out{it.ID, p.Run(ctx, check.TargetFor(it))}; done <- struct{}{} }()
	}
	for range targets {
		<-done
	}
	if *asJSON {
		return json.NewEncoder(os.Stdout).Encode(results)
	}
	for _, r := range results {
		printResult(r.ID, r.Result)
	}
	return nil
}

func printResult(id string, r *check.Result) {
	mark := map[check.Status]string{check.Up: "\033[32m●\033[0m", check.Degraded: "\033[33m●\033[0m", check.Down: "\033[31m●\033[0m"}[r.Status]
	fmt.Printf("%s %s  %s", mark, id, strings.ToUpper(string(r.Status)))
	if r.Reason != "" {
		fmt.Printf("  (%s)", r.Reason)
	}
	fmt.Println()
	ok := func(b bool) string {
		if b {
			return "ok  "
		}
		return "FAIL"
	}
	if d := r.DNS; d != nil {
		line := fmt.Sprintf("    dns   %s %s → %s", ok(d.OK), d.Host, strings.Join(d.Addrs, ", "))
		if d.Error != "" {
			line += " " + d.Error
		}
		if d.Matches != nil && !*d.Matches {
			line += "  (does not match expected IP)"
		}
		fmt.Println(line)
	}
	for _, pr := range []*check.PingResult{r.PingIP, r.PingHost} {
		if pr != nil {
			fmt.Printf("    ping  %s %s (%s) %.1fms %s\n", ok(pr.OK), pr.Target, pr.Addr, pr.RTTms, pr.Error)
		}
	}
	if h := r.HTTP; h != nil {
		fmt.Printf("    http  %s %s %d %.0fms %s\n", ok(h.OK), h.URL, h.Code, h.Ms, h.Error)
	}
	if t := r.TLS; t != nil {
		if t.Error != "" {
			fmt.Printf("    tls   FAIL %s\n", t.Error)
		} else {
			v := "trusted"
			if !t.Verified {
				v = "untrusted: " + t.VerifyError
			}
			fmt.Printf("    tls   %s expires %s (%d days), %s, issuer %s\n", ok(!t.Warn), t.NotAfter.Format("2006-01-02"), t.DaysLeft, v, t.Issuer)
		}
	}
	for _, t := range r.TCP {
		fmt.Printf("    tcp   %s %s %.0fms %s\n", ok(t.OK), t.Addr, t.Ms, t.Error)
	}
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// --- validate / history / rollback / passwd --------------------------------

func cmdValidate(args []string) error {
	fs, g := newFlags("validate")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	path := g.config
	if len(pos) > 0 {
		path = pos[0]
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	cfg, err := config.Parse(raw)
	if err != nil {
		return err
	}
	n, m := 0, 0
	for _, it := range cfg.Items() {
		n++
		if it.Check != nil {
			m++
		}
	}
	fmt.Printf("%s is valid: %d groups, %d items (%d monitored)\n", path, len(cfg.Groups), n, m)
	return nil
}

func cmdHistory(args []string) error {
	fs, g := newFlags("history")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	store, err := openStore(g)
	if err != nil {
		return err
	}
	h, err := store.History()
	if err != nil {
		return err
	}
	if len(h) == 0 {
		fmt.Println("no backups yet")
		return nil
	}
	for i, e := range h {
		fmt.Printf("%3d  %s  %s  %6d bytes  %s\n", i+1, e.Time.Local().Format("2006-01-02 15:04:05"), e.Version, e.Size, e.Name)
	}
	return nil
}

func cmdRollback(args []string) error {
	fs, g := newFlags("rollback")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: beacon rollback <name|N>")
	}
	store, err := openStore(g)
	if err != nil {
		return err
	}
	name := pos[0]
	if n, err := strconv.Atoi(name); err == nil {
		h, _ := store.History()
		if n < 1 || n > len(h) {
			return fmt.Errorf("there are %d backups", len(h))
		}
		name = h[n-1].Name
	}
	v, err := store.Rollback(name)
	if err != nil {
		return err
	}
	fmt.Printf("restored %s (version %s); the previous file was backed up\n", name, v)
	return nil
}

func cmdPasswd(args []string) error {
	fs, g := newFlags("passwd")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	var pw string
	if term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Print("New admin password: ")
		a, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		if err != nil {
			return err
		}
		fmt.Print("Again: ")
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		if err != nil {
			return err
		}
		if string(a) != string(b) {
			return errors.New("passwords do not match")
		}
		pw = string(a)
	} else {
		sc := bufio.NewScanner(os.Stdin)
		sc.Scan()
		pw = strings.TrimRight(sc.Text(), "\r\n")
	}
	if err := server.SetPassword(g.data, pw); err != nil {
		return err
	}
	fmt.Println("password saved; existing sessions were signed out. A running server picks it up within seconds.")
	return nil
}

func cmdLog(args []string) error {
	fs, g := newFlags("log")
	probe := fs.String("probe", "", "only this probe (dns, ping_ip, ping_host, http, tls, tcp:ADDR, status)")
	n := fs.Int("n", 50, "how many events")
	asJSON := fs.Bool("json", false, "print JSON")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	path := filepath.Join(g.data, "beacon.db")
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("no history at %s (has the server run with --data %s?)", path, g.data)
	}
	db, err := history.OpenReadOnly(path)
	if err != nil {
		return err
	}
	defer db.Close()
	var ev []history.Event
	switch {
	case len(pos) > 0:
		ev, err = db.Events(pos[0], *probe, *n)
		for i := range ev {
			ev[i].Item = pos[0]
		}
	case *probe != "":
		return errors.New("--probe needs a service id")
	default:
		ev, err = db.AllEvents(*n)
	}
	if err != nil {
		return err
	}
	if *asJSON {
		return json.NewEncoder(os.Stdout).Encode(ev)
	}
	if len(ev) == 0 {
		fmt.Println("no state changes recorded")
		return nil
	}
	tty := term.IsTerminal(int(os.Stdout.Fd()))
	color := map[string]string{"ok": "32", "up": "32", "warn": "33", "degraded": "33", "fail": "31", "down": "31"}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	for _, e := range ev {
		to := e.To
		if c := color[to]; c != "" && tty {
			to = "\033[" + c + "m" + to + "\033[0m"
		}
		from := e.From
		if from == "" {
			from = "(first check)"
		}
		change := from + " → " + to
		if e.Key == "config" {
			change = "settings changed"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", time.UnixMilli(e.T).Format("2006-01-02 15:04:05"), e.Item, e.Key, change, e.Detail)
	}
	return tw.Flush()
}
