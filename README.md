# beacon

A self-hosted start page for every browser and device in the homelab: shortcuts, plus live health checks for the services behind them.

- **Shortcuts**: icon, name and link (opens in a new tab), grouped and searchable.
- **Monitored services**: each check runs DNS resolution, ICMP ping by IP *and* by DNS name, an HTTP status check, TLS certificate inspection (expiry, issuer, trust) and optional TCP ports. Each card shows a status dot, a 30-check uptime bar and a badge per probe. **Click any badge** for that probe's story: how long it has been in its current state, when it last worked, when it last failed and why, its success rate over 24h/7d/30d, its recent state changes, and a suggested next step. Click the card's status area for the whole service: every probe, uptime, response time and a change log.
- **Three ways to edit, one source of truth**: the admin panel in the page, `config.yaml` by hand (or in git), and the `beacon` CLI. All three write the same file, and the running server reloads it within ~2 s.

Other features:

| | |
|---|---|
| **Troubleshooting history** | Every probe's state changes are recorded (`ok → fail at 09:14: connection refused`), in the page and with `beacon log`. "Failing for 3h, last OK yesterday 21:40" answers most of "what happened?" before you open a terminal. |
| **DNS drift detection** | Set `ip:` on a service and beacon warns when DNS resolves the name somewhere else. |
| **Cert expiry warnings** | Shown on the card and in a header chip, and sent as a notification once when a cert crosses `cert_warn_days`. |
| **Alerts** | ntfy or generic JSON webhook when a service goes down or recovers. A change must hold for two consecutive checks, so flapping doesn't page you. |
| **LAN vs remote URLs** | Give an item an `external_url`. Visitors from `internal_cidrs` get `url`, everyone else gets `external_url`, and the other one is a small link on hover. |
| **Search** | Type anywhere to filter. Enter opens the top match, Ctrl+Enter searches the web, `!gh foo` uses a bang, and typing a hostname goes there. |
| **Config history** | Every save keeps the previous file (last 50). Roll back from the panel or with `beacon rollback 1`. A rollback is itself backed up, so it can be undone. |
| **Conflict-safe edits** | Saves carry the version they started from. If the CLI or another browser saved in between, you get a conflict, never a silent overwrite. |
| **Icon cache** | [dashboard-icons](https://github.com/homarr-labs/dashboard-icons) names, image URLs, uploads, emoji, or the site's own favicon. Fetched once and served from `/data`, so browsers never call a CDN and the page works offline. |
| **PWA** | "Add to Home Screen" on phones and tablets; the page shell loads offline. |
| **Prometheus** | `/metrics`: up, degraded, HTTP latency, ping RTT, cert expiry timestamp, uptime ratio. |
| **Themes** | Green and cyan on black. Auto/dark/light (each device can override), optional accent override and background image. Logo files are in `web/static/brand/`. |

## Run it

```sh
mkdir -p config data && sudo chown 1000:1000 config data   # match `user:` in compose.yaml
docker compose up -d --build
docker exec -it beacon beacon passwd                        # enables the admin panel
```

Open `http://<host>:8080` and set it as the home/new-tab page in each browser. A starter `config/config.yaml` is written on first run.

**Where to run it:** checks run *from the beacon host*, so put it somewhere that can reach everything you monitor, normally on the server LAN. To use it away from home, put it behind your reverse proxy *with* authentication (Authelia, Authentik, oauth2-proxy, Tailscale…). The status API lists internal hostnames and IPs.

### Behind a reverse proxy

```yaml
environment:
  BEACON_TRUSTED_PROXIES: 172.18.0.0/16   # your proxy's address or network
  BEACON_TRUSTED_HEADER: Remote-User      # optional: SSO user = admin, no password needed
```

`X-Forwarded-For` (used for the LAN/remote URL choice and login rate limiting) and the user header are honoured **only** from `BEACON_TRUSTED_PROXIES`.

### Ping inside containers

beacon uses unprivileged ICMP sockets, so it needs no root or `CAP_NET_RAW`. The kernel must allow the process's group via `net.ipv4.ping_group_range`. Docker allows it by default, and `compose.yaml` sets it explicitly. With **rootless Podman**, set it to your own gid (e.g. `"1000 1000"`), because the range must map into the user namespace. If ping isn't allowed, cards show `Ping n/a` and nothing else breaks.

### .lan names

If your internal names only resolve on your own DNS server, either set `dns: [10.0.0.53]` in compose or `checks.dns_server` in the config. The second makes beacon resolve through that server, which is also what DNS-drift detection checks against.

## Configure

```yaml
title: Homelab
subtitle: Start page
theme: auto               # auto | dark | light
# accent: "#46f400"       # optional override of the brand green

search:
  engine: https://duckduckgo.com/?q={q}
  bangs:
    - { key: gh, url: "https://github.com/search?q={q}" }

checks:
  interval: 60s           # per-service override: check.interval
  timeout: 5s
  cert_warn_days: 21
  history_days: 30        # how long check history is kept
  dns_server: 10.0.0.53   # optional

network:
  internal_cidrs: [10.0.0.0/8, 192.168.0.0/16]

notify:
  webhook_url: https://ntfy.sh/my-homelab
  format: ntfy            # ntfy | json

groups:
  - name: Infrastructure
    items:
      # A plain shortcut
      - name: Router
        url: https://unifi.lan
        icon: unifi

      # A monitored service: having a `check:` block (even `check: {}`) turns it on
      - name: Proxmox
        url: https://pve.lan:8006
        external_url: https://pve.example.com
        icon: proxmox
        description: Hypervisor
        check:
          host: pve.lan          # DNS name to resolve + ping (default: URL host)
          ip: 10.0.0.5           # pinged directly, and compared with DNS
          insecure: true         # self-signed is fine for the HTTP check; cert is still reported
          tcp: ["22"]            # extra ports; "port" or "host:port"
          expect_status: [200, 401]
          # url: https://pve.lan:8006/api2/json/version   # probe a different URL; "none" skips HTTP
          # no_ping: true
          # interval: 30s
```

**Icons**: a dashboard-icons name (`plex`, `home-assistant`, `github-light` for dark logos), an image URL, `file:name.png` (uploaded in the panel, stored in `data/icons/custom/`), an emoji, or leave it empty to use the site's favicon. Images that fail to load fall back to a coloured letter.

**Status rules**: the *primary* probe decides up or down: HTTP if there is one, else TCP, else ping. Any other failure (no ping reply, DNS mismatch, closed extra port, a cert inside the warning window or expired) makes the service **degraded**.

Comments: saves from the admin forms and the CLI rewrite the file and drop comments. The panel's **YAML** editor (and your own editor) saves byte-for-byte, comments included. If a hand edit leaves the file invalid, the last good config stays live, the panel shows the errors, and the forms and CLI refuse to overwrite your broken edit until it's fixed.

## CLI

Run `beacon` inside the container (`docker exec beacon beacon …`) or on any host with access to the config file.

```sh
beacon list
beacon add --group Media --name Jellyfin --url http://jellyfin.lan:8096 --icon jellyfin --check --tcp 8096
beacon edit jellyfin --external-url https://watch.example.com --desc "Movies & TV"
beacon edit jellyfin --no-check            # back to a plain link
beacon move jellyfin --group Apps --pos 1
beacon rm jellyfin
beacon group add|rm|rename <name> [new]
beacon check [id...]                       # run checks now, print results (--json available)
beacon log [id] [--probe ping_ip] [-n 50]  # state changes recorded by the server, newest first
beacon validate [file]                     # e.g. in a pre-commit hook or CI
beacon history
beacon rollback 1                          # most recent backup
beacon passwd                              # applies without restart; signs everyone out
```

## Files: what lives where

beacon keeps three kinds of data apart:

| | Where | In the code repo? |
|---|---|---|
| **Code** (this repo) | GitHub | yes |
| **What to show and monitor** (your shortcuts) | `config/config.yaml`: YAML so you can hand-edit, diff and script it | **no**: it holds internal hostnames, IPs and webhook tokens. It is `.gitignore`d. Back it up with your other container data, or keep it in a separate *private* repo if you want its history in git. |
| **What beacon observed** (check results, state changes) | `data/beacon.db`, SQLite | no |

| Path | What | Back up? |
|---|---|---|
| `config/config.yaml` | everything you configure | **yes** |
| `config/.history/` | previous versions (last 50) | optional |
| `data/beacon.db` | check results, probe state, change log (`history_days`, default 30) | optional: losing it loses only history |
| `data/auth.json` | bcrypt password hash and session key (mode 600) | optional |
| `data/icons/` | icon cache and uploads | uploads only |

The history database is small: about 1 row per check, so 30 services at a 60s interval for 30 days is roughly 1.3M rows (tens of MB). Old rows are purged hourly. It migrates itself on upgrade, and refuses to open a database written by a *newer* beacon rather than guess.

Mount the `config` **directory**, not the single file: saves replace the file atomically, which a single-file bind mount doesn't see.

## Prebuilt image

Every push to `main` builds `ghcr.io/ehbush/beacon:latest` with GitHub Actions (`.github/workflows/ci.yml`); version tags `vX.Y.Z` also publish `:X.Y.Z` and `:X.Y`. Pin a version tag if you want easy rollbacks. To use the image instead of building locally, replace `build: .` in `compose.yaml` with that image, or:

```sh
docker run -d --name beacon --restart unless-stopped \
  -p 8080:8080 --user 1000:1000 \
  --sysctl net.ipv4.ping_group_range="0 2147483647" \
  -v "$PWD/config:/config" -v "$PWD/data:/data" \
  ghcr.io/ehbush/beacon:latest
docker exec -it beacon beacon passwd
```

Whatever runs it, the same rules apply:

- **Network:** beacon must be able to reach what it monitors. Some setups (for example macvlan/ipvlan networks) can't reach the container host's own IP, so services on that host would show as down; a plain bridge or host network avoids that.
- **User:** run as a user that owns the mounted `config` and `data` directories.
- **Data on a local disk:** keep `/data` on a local filesystem, not a network share or a union/FUSE filesystem, because SQLite needs reliable file locking.

## Develop

Go 1.27, standard library plus `go.yaml.in/yaml/v3`, `pro-bing`, `x/crypto`, `x/term` and `modernc.org/sqlite` (pure Go, so the binary stays static with no cgo). The frontend is plain JS/CSS in `web/static`, embedded into the binary, with no build step.

```sh
go test ./...
go run . serve --config ./config.yaml --data ./data
```
