# Vitals

Real-time infrastructure monitoring with every feature included: per-second metrics, machine-learning anomaly detection, alerts, notifications, custom dashboards and multi-node views. No tiers, no node limits, no paywall, no cloud account. One static binary that monitors the machine it runs on and, as a parent, any number of others.

![Metrics overview](docs/screenshots/overview.png)

## What you get

| Capability | In Vitals |
|---|---|
| Nodes | Unlimited. Children stream to parents and parents can chain, with automatic gap replay after disconnects. |
| Resolution & retention | Per-second collection; three storage tiers (per-second, per-minute, per-hour) sized by disk budget. |
| Anomaly detection | An unsupervised model per metric, scoring every sample. Anomaly ribbon on every chart, node anomaly rate, anomaly advisor. |
| Metric correlations | Highlight an interval and rank every metric by how much it changed (KS two-sample test or volume), on values or anomaly rates. |
| Alerts | 21 stock alerts plus your own, created and **tested from the UI**, or from YAML. Netdata-style expressions, lookups, hysteresis, delays, repeats. |
| Silencing | Silencing rules by alert, node, context and severity, with time windows. |
| Notifications | Webhook, Slack, Discord, Microsoft Teams, Telegram, PagerDuty, Opsgenie, Splunk On-Call, Alertmanager, ntfy, Gotify, Pushover, Mattermost, Rocket.Chat, Google Chat, Matrix, Twilio SMS, email (SMTP) and custom scripts. All of them, any number of channels, with routing filters. |
| Custom dashboards | Unlimited, shared, with chart, number and text tiles; pin any chart from anywhere. |
| Multi-node views | Every chart can aggregate any set of nodes, grouped by dimension, node or instance. |
| Functions | Live process table, network connections, systemd journal / syslog search, systemd services and mount points, plus every function a plugin offers (database top queries, deadlocks...), on any node, including through parents. |
| Access control | Users with roles (viewer, manager, admin), API tokens, anonymous read-only mode, audit log of every change. |
| Netdata collectors | Netdata's own plugins (go.d with its 100+ modules, python.d, charts.d, ebpf, systemd-journal, network-viewer, custom `*.plugin`) run unmodified, with their functions, virtual nodes and collector jobs. See [Netdata collectors](#netdata-collectors). |
| Integrations | Prometheus scraping and `/allmetrics` endpoint, exporting to Graphite, OpenTSDB, InfluxDB, JSON and Prometheus remote write. |

<p>
  <img src="docs/screenshots/anomalies.png" width="32%" alt="Anomaly advisor">
  <img src="docs/screenshots/dashboard.png" width="32%" alt="Custom dashboard">
  <img src="docs/screenshots/nodes.png" width="32%" alt="Nodes streaming to a parent">
</p>

## Quick start

```sh
go build -o vitals ./cmd/vitals         # Go 1.24+, no cgo
sudo ./vitals                            # data in /var/lib/vitals, dashboard on :19990
```

Open `http://<host>:19990/`. Anyone who can reach it can view metrics; to change things, sign in as `admin` with the password printed at first start (also saved in `/var/lib/vitals/initial-admin-password`).

Try it without root and without touching `/var/lib`:

```sh
./vitals -data-dir ./data -listen 127.0.0.1:19990
```

### Install as a service

```sh
sudo ./packaging/install.sh          # builds, installs to /usr/local/bin, enables vitals.service
sudo ./packaging/install.sh --uninstall
```

Config lives in `/etc/vitals/vitals.yaml` (start from [`vitals.example.yaml`](vitals.example.yaml), which documents every option), plugins in `/etc/vitals/plugins.d/`, alert files in `/etc/vitals/health.d/`.

### Docker

```sh
docker build -t vitals .
docker run -d --name vitals --pid=host --network=host \
  -v /proc:/host/proc:ro -v /sys:/host/sys:ro -v /etc/os-release:/host/etc/os-release:ro \
  -v /var/run/docker.sock:/var/run/docker.sock:ro \
  -v vitals-data:/var/lib/vitals \
  -e VITALS_HOSTNAME="$(hostname)" vitals
```

`VITALS_STREAM_DESTINATION` and `VITALS_STREAM_API_KEY` turn a container into a child of a parent.

### Command line

```
vitals [-config FILE] [-data-dir DIR] [-listen ADDR] [run]
vitals [-config FILE] reset-password USER     # reads the new password from stdin
vitals -version
```

Without `-config`, `/etc/vitals/vitals.yaml` is used if it exists.

## Using the dashboard

- **Scope and time.** The node picker at the top switches between one node and all nodes; the time picker offers relative windows (5 minutes to a year) or a custom range. Space pauses and resumes.
- **Charts.** Hover to read values (all charts share the cursor), drag to zoom into a range, double-click to go back to live. Click a legend entry to toggle a dimension; Alt/Cmd-click to show only that one. Each chart's menu exports CSV, shows the data as a table, changes the time aggregation, or pins it to a dashboard.
- **Anomaly ribbon.** The thin purple lane above every plot shows how much of that chart was flagged anomalous at each moment.
- **Shift+drag** highlights an interval on every chart. The Anomalies page ranks metrics by anomaly rate inside it; Correlations ranks the metrics that changed most compared to the period before it.
- **Metrics** groups every chart by section and family with a filterable table of contents. With "All nodes" selected, each chart aggregates the same metric across nodes; switch its grouping to *by node* or *by instance* to compare them.

## Streaming: parents and children

On the parent:

```yaml
stream:
  accept_api_keys: ["a-long-random-key"]
```

On each child:

```yaml
stream:
  destination: http://parent.example:19990
  api_key: a-long-random-key
```

Children send chart definitions, every sample and its anomaly bit over a gzip-compressed HTTP stream. On reconnect the parent reports what it already has and the child replays the gap from its own database (`replay`, default 1h). The parent shows each child as a node with its own alerts, and forwards Functions calls to it. A parent that is itself a child can pass its children further up with `forward_children: true`.

## Alerts

Stock alerts cover CPU, iowait, load, RAM, swap, OOM kills, disk space and inodes, disk utilization, network errors, TCP listen overflows, file descriptors, conntrack, node anomaly rate, container memory and the HTTP, port and certificate checks. Override any of them by name (in a file or from the UI), disable them, or write your own:

```yaml
- name: api_latency
  on: httpcheck.response_time        # context to attach to (one instance per matching chart)
  hosts: 'api-* !api-canary'         # optional pattern on hostnames
  charts: 'httpcheck_*'              # optional pattern on chart ids
  lookup: 'average -5m unaligned of time'
  every: 30s
  warn: '$this > (($status >= $WARNING) ? 400 : 500)'   # hysteresis
  crit: '$this > 2000'
  delay: 'down 5m multiplier 1.5 max 1h'
  repeat: 'critical 30m'
  units: ms
  summary: 'Slow API on ${label:job}'
```

Quote expressions in YAML: the `? :` operator otherwise confuses the parser.

- **lookup**: `average|min|max|sum|incremental-sum -<duration> [at -<offset>] [unaligned] [percentage] [absolute] [of dim1,dim2|*]` → `$this`.
- **calc**: optional expression over `$this`, the latest value of any dimension (`$user`), other alerts on the same chart or node (`$cpu_usage`), `$now`, `$update_every`, `$last_collected_t`, `$cores`, `$ram_total` (MiB) and functions such as `abs()`, `min()`, `max()`.
- **warn / crit**: expressions; `$status`, `$WARNING`, `$CRITICAL`, `$this`, `AND`, `OR`, `NOT`, ternaries, comparisons and arithmetic.
- **Test** in the UI evaluates a draft against every matching chart before you save it.

Every status change is kept in the alert log. Silencing rules mute notifications (alerts keep being evaluated and logged).

## Notifications

Add channels in *Settings → Notifications* or in `vitals.yaml`. Each channel can filter by severity, alert name pattern, hostname pattern, alert class and recipient tag (`to:`). Deliveries are retried and listed in a history table; *Send test* checks a channel end to end. Secrets are never sent back to the browser.

## Machine learning

For each dimension Vitals trains a small k-means model (k=2) on six features (the value's differences, smoothed, with lagged copies) over the last `train_window` (6h by default) and retrains hourly. A sample is flagged anomalous when its distance to the nearest cluster centre reaches `threshold` (0.99) of the range of distances seen in training, i.e. it looks unlike almost anything in the recent history. Anomaly bits are stored with the samples, so anomaly rates are available at every tier and for every past window. Isolated flags are normal; real incidents show up as many metrics turning anomalous together, which the node anomaly rate and the advisor surface. Models train from the stored history, so they resume right after a restart. Set `ml.enabled: false` to turn it off.

## Collecting more

- **Built in**: `/proc` and `/sys` (CPU, interrupts, memory, PSI, disks, filesystems, network, TCP/UDP, sockets, softnet, conntrack, entropy, ZFS ARC), applications and users, cgroups (Docker, Podman, Kubernetes/CRI, LXC, systemd services), hardware sensors and batteries.
- **Service collectors** (auto-detected on localhost, or configured): nginx, Apache, Redis, Memcached, HTTP checks, TCP port checks, TLS certificate expiry, DNS queries.
- **Prometheus**: scrape any `/metrics` endpoint; counters become rates, each metric family becomes a chart.
- **External plugins**: Netdata's collectors, and any executable named `*.plugin` that speaks Netdata's plugins.d text protocol on stdout. See [`examples/plugins/example.plugin`](examples/plugins/example.plugin) and the next section.

## Netdata collectors

Vitals runs Netdata's external plugins as Netdata does, so the collectors you already use keep working: go.d.plugin (MySQL, PostgreSQL, Redis, nginx, SNMP, Kubernetes, ...), python.d.plugin, charts.d.plugin, ebpf.plugin, systemd-journal.plugin, network-viewer.plugin, ipmi.plugin and your own `*.plugin` programs.

**Getting the plugins.** Vitals looks for them where Netdata installs them (distribution packages, `/opt/netdata`, `/usr/local`). If Netdata is already installed, stop the agent so the collectors do not run twice (`systemctl disable --now netdata`) and Vitals takes over its plugins and configuration. Without Netdata, install only its plugins:

```sh
sudo ./packaging/netdata-plugins.sh          # latest release; or give a version, e.g. v2.13.0
```

This downloads Netdata's official static build, checks its SHA-256, and unpacks just the plugins and their stock configuration into `/opt/vitals/netdata`, without running Netdata's installer. Vitals picks them up within a minute.

**Configuring collectors.** Exactly as for Netdata: `go.d/*.conf`, `python.d/*.conf`, `charts.d/*.conf` in the Netdata configuration directory (`/etc/netdata`, `/opt/netdata/etc/netdata`, or `/opt/vitals/netdata/etc/netdata`). `[plugins]` and `[plugin:NAME]` in `netdata.conf` are honoured; the `plugins:` section of `vitals.yaml` overrides them (enable or disable a plugin, its frequency, extra arguments).

**What works:**

- The whole plugins.d protocol: charts and dimensions with every algorithm, chart and host labels, float values, counter wrap-around, obsolete charts (removed after an hour), `TRUST_DURATIONS`, `DISABLE` and `EXIT`.
- Variables (`VARIABLE`) are usable in Vitals alerts, e.g. `warn: $this > $max_connections * 0.8`.
- Virtual nodes (`HOST_DEFINE`): SNMP devices and other remote systems a plugin monitors appear as nodes of their own, stream to parents, and go stale when the plugin stops reporting them.
- Functions: whatever a plugin registers (database top queries, running queries, deadlock and error details, `systemd-journal`, `network-connections`, ...) appears on the Functions page with its tables, filters and selectors, on the local node and through parents.
- Collector jobs (dynamic configuration): go.d waits for the agent to confirm each job before collecting; Vitals confirms them, remembers the jobs you disable, and lists every job in *Settings → Plugins* with its status, configuration, and Enable / Disable / Restart buttons.
- Netdata's restart rules: a plugin that exits after collecting is restarted, one that fails before producing anything, or keeps failing, is disabled with its last log lines shown.
- The environment Netdata gives plugins (`NETDATA_USER_CONFIG_DIR`, `NETDATA_STOCK_CONFIG_DIR`, `NETDATA_LIB_DIR`, `NETDATA_HOST_PREFIX`...). Their state lives in `<data_dir>/netdata`.

**Differences.** Collector jobs cannot be added or edited from the dashboard: edit the `.conf` files and restart the plugin. apps.plugin is off while Vitals' own applications collector (`collectors.apps`) is on, since both draw the same charts. Heatmap charts are drawn as stacked areas. Netdata's `health.d/*.conf` alerts are not imported: write Vitals alerts on the plugin's contexts instead (e.g. `on: mysql.queries`).

## Exporting

```yaml
exporting:
  - name: graphite
    type: graphite              # graphite | opentsdb | opentsdb-http | influxdb | json | prometheus-remote-write
    destination: 10.0.0.10:2003
    every: 10s
    charts: 'system.* disk.*'
```

`GET /api/v1/allmetrics?format=prometheus` exposes the latest values of every node in Prometheus format (`format=json` and `format=shell` also work).

## HTTP API

All endpoints are under `/api/v1`, return JSON, and accept the session cookie or `Authorization: Bearer <token>` (create tokens in *Settings → API tokens*). Write requests must send `Content-Type: application/json`.

| Endpoint | Purpose |
|---|---|
| `GET info`, `GET nodes`, `DELETE nodes/{guid}` | agent status, nodes |
| `GET charts?host=`, `GET contexts?hosts=` | chart and context catalogs |
| `GET data?host=&chart=&after=&before=&points=&group=&dims=&tier=` | one chart's data (`after`/`before` relative when ≤ 0) |
| `GET composite?context=&hosts=&group_by=&agg=&dims=&instances=` | a context across nodes |
| `POST correlate`, `GET anomalies?hosts=&after=&before=` | correlations, anomaly advisor |
| `GET alerts`, `GET alerts/log`, `GET/POST/DELETE alerts/config`, `POST alerts/test`, `GET/POST/DELETE alerts/silences` | health |
| `GET notifications/types`, `GET/POST/DELETE notifications/channels`, `POST notifications/channels/{id}/test`, `GET notifications/history` | notifications |
| `GET/POST/DELETE dashboards` | custom dashboards |
| `GET functions?host=`, `GET function?host=&name=&…` | functions |
| `GET plugins`, `POST plugins/{name}/restart`, `POST plugins/config?id=&cmd=` | external plugins and their collector jobs (`cmd`: `get`, `enable`, `disable`, `restart`, `schema`...) |
| `GET/POST/DELETE users`, `GET/POST/DELETE tokens`, `GET audit` | administration |
| `GET allmetrics`, `GET badge.svg?host=&chart=` or `&alarm=` | Prometheus export, embeddable SVG badges |

## Security

- With `auth.enabled` (the default) every change needs a signed-in user. Roles: **viewer** (metrics and Functions, which can show process command lines and logs), **manager** (also alerts, silences, notifications, dashboards), **admin** (also users, tokens, nodes). `anonymous_read: false` requires a login to see anything.
- Passwords are stored as PBKDF2-SHA256 hashes; sign-ins are rate limited per IP; sessions use `HttpOnly`, `SameSite=Strict` cookies.
- Put the dashboard behind TLS (`web.tls_cert`/`tls_key`, or a reverse proxy) when it is reachable beyond a trusted network, and use long random streaming keys.
- **Running unprivileged.** Vitals runs as root by default so it can read every process's I/O, file descriptors and cgroups. It works as an ordinary user too: those per-process details are then limited to that user's processes, and the logs function needs membership in `systemd-journal` or `adm`.

## Architecture

```
collectors ──▶ engine ──▶ ML detector ──▶ storage (tier0 ▶ tier1 ▶ tier2)
 (/proc, apps,    │                           ▲
  cgroups, plugins,├──▶ health ──▶ notifications│
  prometheus, …)   ├──▶ stream sender ──▶ parent (same pipeline, per child node)
                   └──▶ exporters
web server: REST API + embedded dashboard (vanilla JS + uPlot)
```

Storage is an append-only, page-based time-series store: fixed-size pages of XOR-delta, compressed float32 values with an anomaly bit per sample (tier 0) or min/max/sum/count/anomaly aggregates (tiers 1 and 2), CRC-checked, rotated by size. Code layout:

```
cmd/vitals            entry point and wiring
internal/storage      tiered time-series database
internal/ml           anomaly detection
internal/engine       hosts, charts, ingestion, queries, correlations
internal/collectors   data collection, Prometheus, services
internal/plugind      external plugins: Netdata's plugins.d protocol, jobs, functions, virtual nodes
internal/health       alert expressions, evaluation, log
internal/notify       notification integrations
internal/stream       parent/child streaming and function routing
internal/export       exporting and Prometheus formats
internal/auth, state  users, sessions, tokens, persisted UI state, audit
internal/functions    processes, connections, logs, services, mounts
internal/web          HTTP API and the dashboard (internal/web/static)
```

## Development

```sh
go test ./...
go vet ./...
go run ./cmd/vitals -data-dir /tmp/vitals -listen 127.0.0.1:19990
```

The dashboard is plain ES modules in `internal/web/static/js` (no build step), embedded into the binary at compile time; uPlot (MIT) is vendored.

## Not included (yet)

Linux is the only supported platform for system collection (the agent itself builds anywhere Go does). There is no single sign-on (OIDC/SAML), no Windows or macOS collectors and no mobile app; eBPF metrics come from Netdata's ebpf.plugin. Kubernetes is covered through cgroups and Prometheus scraping, without dedicated kube-state collectors.
