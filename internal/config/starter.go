package config

// Starter is written on first run when no config file exists.
const Starter = `# beacon configuration
#
# Edit this file directly, use the admin panel (the pencil icon on the page),
# or the CLI:  beacon add --group Media --name Jellyfin --url http://jellyfin.lan:8096 --check
# Changes on disk are picked up within a couple of seconds.

title: Homelab
subtitle: ""
theme: auto          # auto | dark | light
# accent: "#46f400"   # optional: override the brand accent colour

search:
  engine: https://duckduckgo.com/?q={q}
  bangs:             # type "!gh beacon" in the search box
    - key: g
      url: https://www.google.com/search?q={q}
    - key: gh
      url: https://github.com/search?q={q}
    - key: yt
      url: https://www.youtube.com/results?search_query={q}

checks:
  interval: 60s
  timeout: 5s
  cert_warn_days: 21
  history_days: 30            # how long check history is kept (in data/beacon.db)
  # dns_server: 10.0.0.53     # resolve through your own DNS (e.g. Pi-hole)

network:
  # Clients in these ranges get each item's url; others get external_url.
  internal_cidrs: [10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, fd00::/8]

notify:
  # webhook_url: https://ntfy.sh/my-homelab-alerts
  format: ntfy       # ntfy | json

groups:
  - name: Services
    items:
      - name: Example (monitored)
        url: https://example.com
        icon: "🌐"
        description: Delete me once you add your own
        check:
          host: example.com
  - name: Links
    items:
      - name: GitHub
        url: https://github.com
        icon: github
`
