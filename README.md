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
| AI troubleshooting | A chat assistant that investigates with live data (metrics, alerts, anomalies, correlations, processes, logs) and explains root causes. "Ask AI" on alerts, charts, anomalies and correlations. Claude, or a model you run yourself. See [AI troubleshooting and reports](#ai-troubleshooting-and-reports). |
| AI reports | Infrastructure summary, performance optimization, capacity planning, anomaly analysis and alert review, on demand or scheduled, delivered by email, Slack, Teams, Telegram, webhooks... |
| MCP server | Every node's data for Claude Code, Claude Desktop, IDEs and other AI clients, over the Model Context Protocol. |
| Alerts | **Netdata's own health.d alerts** (all 1,180 of them, read from a Netdata install), 21 Vitals stock alerts, and your own, created and **tested from the UI**, or in YAML or Netdata's format. Netdata expressions, lookups, label filters, hysteresis, flap damping, repeats. |
| Silencing | Silencing rules by alert, node, context and severity, with time windows. |
| Notifications | Webhook, Slack, Discord, Microsoft Teams, Telegram, PagerDuty, Opsgenie, Splunk On-Call, Splunk HEC, ServiceNow, Alertmanager, Alerta, Dynatrace, ilert, SIGNL4, Amazon SNS, Kafka, ntfy, Gotify, Pushover, Pushbullet, Prowl, Mattermost, Rocket.Chat, Google Chat, Flock, Matrix, IRC, syslog, SMS (Twilio, MessageBird, Kavenegar, SMSEagle, smstools3), email (SMTP) and custom scripts. All of them, any number of channels, with routing filters. |
| Mobile push | Install the dashboard as an app on a phone, tablet or desktop and get alerts as push notifications, with no app store and no relay service in between. Per device: all alerts, critical only or paused, and which nodes. See [Mobile push](#mobile-push). |
| Custom dashboards | Unlimited, shared, with chart, number and text tiles; pin any chart from anywhere. |
| Multi-node views | Every chart can aggregate any set of nodes, grouped by dimension, node or instance. |
| GPUs | Intel (i915, xe) and AMD GPUs with no extra software: how busy the GPU is, its clock, how busy each engine is (3D/compute, video decode/encode...), and **GPU use per process, application and container**, apart from CPU. NVIDIA through Netdata's nvidia_smi collector. See [GPUs](#gpus). |
| Functions | Live process table (CPU, GPU, memory, disk I/O, container), network connections, log search (systemd journal, the log files it finds, container logs), systemd services and mount points, plus every function a plugin offers (database top queries, deadlocks...), on any node, including through parents. |
| Access control | Users with roles (viewer, manager, admin), API tokens, anonymous read-only mode, audit log of every change. |
| Netdata collectors | Netdata's own plugins (go.d with its 100+ modules, python.d, charts.d, ebpf, systemd-journal, network-viewer, custom `*.plugin`) run unmodified, with their functions, virtual nodes and collector jobs. See [Netdata collectors](#netdata-collectors). |
| Netdata API | Netdata's agent API (`/api/v1`, `/api/v2`, `/api/v3`), so scripts, Home Assistant's Netdata integration, Nagios/Zabbix checks, badges and Prometheus scrapes written for Netdata work unchanged. See [Netdata API](#netdata-api). |
| Integrations | Prometheus scraping and `/allmetrics` endpoint, exporting to Graphite, OpenTSDB, InfluxDB, JSON, Prometheus remote write, AWS Kinesis, Google Cloud Pub/Sub and MongoDB. |

<p>
  <img src="docs/screenshots/anomalies.png" width="32%" alt="Anomaly advisor">
  <img src="docs/screenshots/dashboard.png" width="32%" alt="Custom dashboard">
  <img src="docs/screenshots/nodes.png" width="32%" alt="Nodes streaming to a parent">
</p>

## Quick start

```sh
go build -o vitals ./cmd/vitals         # Go 1.25+, no cgo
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

Ready-made images for x86-64 and 64-bit ARM (Raspberry Pi with a 64-bit OS, ARM servers) are published as `ghcr.io/myst1crule/vitals`, rebuilt on every change. [`compose.yaml`](compose.yaml) runs one that monitors the machine Docker runs on. Every setting is in the file: change the values in place, and leave a value empty to keep that setting off.

```yaml
services:
  vitals:
    image: ghcr.io/myst1crule/vitals:latest   # or sha-<commit> to stay on one build
    container_name: vitals
    restart: unless-stopped
    network_mode: host      # the host's network, processes and hostname,
    pid: host               # so Vitals reports the machine and not the container
    uts: host
    cap_add:
      - SYS_PTRACE          # per-process disk I/O and open files of every user's processes
    volumes:
      - /proc:/host/proc:ro
      - /sys:/host/sys:ro
      - /etc/os-release:/host/etc/os-release:ro
      - /var/log:/host/var/log:ro                      # the host's logs, for the Logs page
      - /var/run/docker.sock:/var/run/docker.sock:ro   # container names and logs (gives Vitals the Docker API)
      - vitals-data:/var/lib/vitals
      # - ./vitals.yaml:/etc/vitals/vitals.yaml:ro     # your own configuration
      # - ./health.d:/etc/vitals/health.d:ro           # your own alerts
    environment:
      VITALS_HOSTNAME: ""             # this node's name; empty: the host's name
      VITALS_NETDATA_PLUGINS: ""      # Netdata's collectors to download: "go.d", "go.d,python.d", "all"
      VITALS_NETDATA_VERSION: ""      # their Netdata release, such as "v2.13.0"; empty: the latest
      VITALS_STREAM_DESTINATION: ""   # a parent to stream to, such as "192.168.1.10:19990" (several: space separated)
      VITALS_STREAM_API_KEY: ""       # the key that parent accepts
      VITALS_NETDATA_API_LISTEN: ""   # ":19999" serves Netdata's API on Netdata's port
      VITALS_LOG_PATHS: ""            # more log files, directories or globs, comma separated (mount them under /host)
      ANTHROPIC_API_KEY: ""           # the AI assistant's key (or set it in Settings → AI)

volumes:
  vitals-data:
```

```sh
docker compose up -d
docker compose logs vitals                     # shows the admin password at first start
docker compose pull && docker compose up -d    # update
```

**Portainer.** *Stacks → Add stack → Web editor*: paste `compose.yaml`, fill in any values, and deploy. To update, use *Update the stack* with *Re-pull image and redeploy* turned on. Portainer needs a standalone Docker environment, not Swarm, for the host network and process settings. Bind mounts need full paths on the host, such as `/opt/vitals/vitals.yaml:/etc/vitals/vitals.yaml:ro`.

**Netdata's collectors** (the [plugin pack](#netdata-collectors)): set `VITALS_NETDATA_PLUGINS` to `go.d` (the 100+ collectors for databases, web servers, queues, SNMP...), a list such as `go.d,python.d`, or `all`. Before Vitals starts, the container downloads them from Netdata's releases into the data volume, which takes a minute or two the first time. Later starts reuse them and only download again when you change the list or Netdata publishes a new release (unless `VITALS_NETDATA_VERSION` pins one); without internet access the installed ones are kept. Set the collectors up in the dashboard under *Settings → Plugins*; their files are in `/var/lib/vitals/netdata-plugins/etc/netdata` in the volume. Emptying the variable removes the plugins and keeps that configuration.

**Building the image yourself** uses [`compose.build.yaml`](compose.build.yaml) on top, from a clone of this repository. Its `NETDATA_PLUGINS` value builds Netdata's collectors into the image, for machines that cannot download them at start:

```sh
docker compose -f compose.yaml -f compose.build.yaml up -d --build
```

**Configuration beyond these settings**, such as making the node a parent, goes in a config file: copy [`packaging/docker/vitals.yaml`](packaging/docker/vitals.yaml) (it points the collectors at the host's `/proc` and `/sys`) to `./vitals.yaml`, add your settings and uncomment its line in `compose.yaml`:

```yaml
# vitals.yaml for a parent
data_dir: /var/lib/vitals
collectors:
  proc_root: /host/proc
  sys_root: /host/sys
  plugin_dirs: [/etc/vitals/plugins.d]
health:
  config_dirs: [/etc/vitals/health.d]
stream:
  accept_api_keys: ["a-long-random-key"]
```

**Without Compose:**

```sh
docker run -d --name vitals --restart unless-stopped \
  --network=host --pid=host --uts=host --cap-add=SYS_PTRACE \
  -v /proc:/host/proc:ro -v /sys:/host/sys:ro -v /etc/os-release:/host/etc/os-release:ro \
  -v /var/run/docker.sock:/var/run/docker.sock:ro \
  -v vitals-data:/var/lib/vitals \
  ghcr.io/myst1crule/vitals
```

The same variables work with `-e`, such as `-e VITALS_STREAM_DESTINATION=parent.example:19990 -e VITALS_STREAM_API_KEY=a-long-random-key` to make the container a child of a parent. `-e VITALS_HOSTNAME=name` overrides the node's name. `docker build -t vitals .` builds the image from a clone.

### Command line

```
vitals [-config FILE] [-data-dir DIR] [-listen ADDR] [run]
vitals [-config FILE] reset-password USER     # reads the new password from stdin
vitals mcp [-url URL] [-token-file FILE]      # MCP over stdio, for clients without HTTP support
vitals -version
```

Without `-config`, `/etc/vitals/vitals.yaml` is used if it exists.

## Using the dashboard

- **Scope and time.** The node picker at the top switches between one node and all nodes; the time picker offers relative windows (5 minutes to a year) or a custom range. Space pauses and resumes.
- **Charts.** Hover to read values (all charts share the cursor), drag to zoom into a range, double-click to go back to live. Click a legend entry to toggle a dimension; Alt/Cmd-click to show only that one. Each chart's menu exports CSV, shows the data as a table, changes the time aggregation, switches between line, area, stacked and heatmap, or pins it to a dashboard. Heatmaps (histograms from Prometheus and Netdata's plugins) put one bucket per row and color each cell by its value; hover a cell for its bucket, value and share of that interval.
- **Anomaly ribbon.** The thin purple lane above every plot shows how much of that chart was flagged anomalous at each moment.
- **Shift+drag** highlights an interval on every chart. The Anomalies page ranks metrics by anomaly rate inside it; Correlations ranks the metrics that changed most compared to the period before it.
- **Metrics** groups every chart by section and family with a filterable table of contents. With "All nodes" selected, each chart aggregates the same metric across nodes; switch its grouping to *by node* or *by instance* to compare them.
- **Logs** searches the systemd journal, every text log under `/var/log` (Vitals looks through the whole directory rather than a list of names, so unusual names and subdirectories are found too; rotated, compressed and binary files are skipped), and each container's logs through the Docker or Podman API, wherever the engine keeps them (one container, or all of them merged). Filter by priority, container, unit or any field, search the text, zoom on the histogram, or follow live. Logs elsewhere are added with `logs.files` in the config file or `VITALS_LOG_PATHS` in Docker (mount them under `/host`). A line's own level (`ERROR`, `level=warn`, JSON `"level"`) sets its priority; a container's stderr line without one counts as *notice*.

## GPUs

Vitals reads GPUs through the kernel's DRM driver, with nothing to install and no extra privileges for the card itself:

- **Intel** (i915 and xe, integrated and Arc): *GPU busy*, the time the GPU is awake (out of its RC6 sleep state), and the actual and requested clock, from sysfs (`intelgpu.busy`, `intelgpu.frequency`).
- **AMD** (amdgpu): utilization, memory utilization, clocks and VRAM/GTT use (`amdgpu.*`).
- **Every process with a GPU open** (Intel, AMD and other DRM drivers), from the statistics the kernel publishes for each GPU client in `/proc/<pid>/fdinfo`: how busy each engine class is (*render* for 3D and compute, *video* for hardware decode and encode, *video-enhance* for scaling and colour conversion, *copy*), and the client's GPU memory. Vitals sums them per GPU (`gpu.engine_utilization`), per application group and user (`apps.gpu`, `users.gpu`) and per container (`gpu.container_utilization`). The Processes table gets *GPU* (the busy percentage of the process's busiest engine; 100% is one engine busy all the time), *GPU engines* and *GPU memory* columns, and a GPU chart beside the CPU chart.

CPU and GPU are separate: a process's CPU column is only its time on the CPU. A video app (Frigate, Plex, Jellyfin, ffmpeg) using a lot of CPU while the GPU's video engine sits idle is decoding in software: its hardware acceleration is off or not working.

Per-process figures need a kernel that publishes them (for Intel, Linux 5.19 or later); on older kernels the Processes table still shows which processes have the GPU open, as *open (no usage stats)*, and the card's busy and clock charts work. In Docker, the compose file's `pid: host`, `/proc` and `/sys` mounts and `SYS_PTRACE` are all it takes; the container does not need `/dev/dri`. NVIDIA's proprietary driver does not publish these statistics: use the nvidia_smi collector of Netdata's go.d plugin from the [plugin pack](#netdata-collectors), which runs NVIDIA's `nvidia-smi` tool (in Docker, through NVIDIA's container toolkit).

## What Vitals costs

Vitals charts its own use under **Vitals Agent** in the dashboard: *Agent CPU by process* splits the CPU of the agent and of each Netdata plugin it runs (in percent of one core, which is also how `docker stats` and Portainer count), *collector_duration* shows what each of its collectors takes, and *ml_training* the time spent training models. With no plugins, expect a few percent of one core on a small machine with a few dozen containers; most of it is reading `/proc` and the cgroup files each second, so it grows with the number of processes and containers. Netdata's plugins from the plugin pack run as separate processes and count toward the Vitals container too: go.d with many jobs can cost more than Vitals itself, and the chart shows which one it is. To compare, empty `VITALS_NETDATA_PLUGINS`, or turn single collectors off under *Settings → Plugins*.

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

**Failover.** `destination` can list several parents, in order of preference (spaces or commas; `host:port`, a URL, or Netdata's `host:port:SSL`). A child streams to the first that accepts it and moves to the next when the connection fails; while it is on a fallback it checks every `failback` (default 5m, `0s` to stay) whether a preferred parent is back, and returns to it. Whichever parent it lands on gets the missing data replayed. For HTTPS parents with private certificates set `ca_file`, or `tls_skip_verify: true`.

**Parent clusters.** Two or more parents can stream to each other with `forward_children: true`, so each has every node (active-active, like Netdata's parent clusters). Give the children all of them as destinations:

```yaml
# parent-a (parent-b mirrors it)
stream:
  accept_api_keys: ["a-long-random-key"]
  destination: http://parent-b:19990
  api_key: a-long-random-key
  forward_children: true

# children
stream:
  destination: parent-a:19990 parent-b:19990
  api_key: a-long-random-key
```

Each node is taken from one connection at a time: its own, when it is connected directly, otherwise the parent relaying it. A parent never sends a node back to the parent it receives it from, and when a child moves from one parent to the other the data it replays flows on to the first, so both keep a gap-free history.

## Alerts

### Netdata's alerts

Vitals reads the alert files of a Netdata installation, in Netdata's format, at startup and whenever alerts change: the stock ones in `/usr/lib/netdata/conf.d/health.d` and your edits in `/etc/netdata/health.d` (a file there replaces the stock file of the same name, as in Netdata). `netdata.conf`'s `[health]` keys `enabled`, `enable stock health configuration` and `enabled alarms` are honoured. The installation is found automatically, including the one `packaging/netdata-plugins.sh` unpacks into `/opt/vitals/netdata` and the one the container downloads into `/var/lib/vitals/netdata-plugins`; set `health.netdata_stock_dir` / `netdata_user_dir` to point elsewhere, or `health.netdata_alerts: no` to turn this off. Nothing from Netdata is copied into Vitals.

They bind to Vitals' own charts (CPU, load, RAM, swap, disks, network interfaces, TCP/UDP, softnet, entropy, file descriptors, processes, conntrack, anomaly rate...) and to the charts of the Netdata collectors Vitals runs, the same way they do in Netdata. Where a Netdata alert covers a chart, Vitals' own stock alert for it steps aside. In *Alerts → Configuration* the source filter and the *Only in use* switch show which definitions are bound and to how many charts.

You can also drop `*.conf` files in Netdata's format into `/etc/vitals/health.d` next to YAML ones.

### Vitals alerts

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

Every key of Netdata's format is available (YAML names in brackets where they differ):

- **on** with **kind** `template` (a context) or `alarm` (a chart id); without kind, either.
- **lookup**: `METHOD -<duration> [at -<offset>] [every <duration>] [unaligned] [percentage] [absolute] [anomaly-bit] [match-ids|match-names] [null2zero] [of|foreach DIMENSIONS]` → `$this`. Methods: `average`, `median`, `min`, `max`, `sum`, `incremental-sum`, `stddev`, `cv`, `percentileN`, `trimmed-meanN`, `extremes`, `ses`, `des`, `countif(>N)` (percentage of points matching). Dimensions are comma or pipe separated patterns and may contain spaces (`of reserved for root`); the selected dimensions are summed; `foreach` creates one alert per dimension. Without `unaligned` the window is aligned to its own duration, as in Netdata.
- **calc**: optional expression over `$this`, any dimension by id or name (`$user`), `$<dim>_raw`, `$<dim>_last_collected_t`, chart and node variables set by collectors, other alerts on the same chart or node (`$cpu_usage`), `chart.dimension` on the same node, `$now`, `$after`, `$before`, `$update_every`, `$last_collected_t`, `$green`, `$red`, `$active_processors`, `$ram_total` (MiB) and `abs()`, `min()`, `max()`, `round()`, `isnan()`.
- **warn / crit**: expressions; `$status`, `$WARNING`, `$CRITICAL`, `$this`, `AND`, `OR`, `NOT`, ternaries, comparisons (`nan == nan` is true, as in Netdata) and arithmetic.
- **chart labels** (`chart_labels`) and **host labels** (`host_labels`): `key=pattern` filters; the label must exist and match. Nodes get `_os` and `_hostname`. Also **os**, **hosts**, **charts**, **plugin**, **module**.
- **green / red**: thresholds available as `$green` / `$red`.
- **delay**: `up U down D multiplier M max X`. A change is logged at once; its notification waits U (getting worse) or D (getting better), a change that arrives meanwhile supersedes it and multiplies both delays up to X, so flapping alerts go quiet. A status is never notified twice in a row, and a recovery only after a notified problem.
- **repeat**: `warning 1h critical 10m` re-notifies while raised. **options**: `no-clear-notification`. **to**: recipient tags; `silent` sends nothing. `exec` is accepted and ignored (Vitals sends notifications itself).
- **Test** in the UI evaluates a draft against every matching chart before you save it.

Every status change is kept in the alert log. Silencing rules mute notifications (alerts keep being evaluated and logged).

## Notifications

Add channels in *Settings → Notifications* or in `vitals.yaml`. Each channel can filter by severity, alert name pattern, hostname pattern, alert class and recipient tag (`to:`). Deliveries are retried and listed in a history table; *Send test* checks a channel end to end. Secrets are never sent back to the browser.

| Type | Settings |
|---|---|
| `webhook` | `url`, `method`, `headers` (`K: V; K2: V2`), `secret` (bearer token). Body: the event, title, message, severity and link as JSON. |
| `slack`, `mattermost`, `rocketchat` | `url` (incoming webhook), `channel` |
| `discord`, `teams`, `googlechat`, `flock`, `signl4` | `url` (webhook) |
| `telegram` | `bot_token`, `chat_id` |
| `matrix` | `homeserver`, `room_id`, `access_token` |
| `irc` | `server` (`host:port`; TLS by default on 6697, or `tls: true`), `channels` (channels are joined; nicks get a private message), `nick`, `realname`, `password` |
| `pagerduty` | `routing_key`. Recoveries resolve the incident. |
| `opsgenie` | `api_key`, `api_url` (EU: `https://api.eu.opsgenie.com`). Recoveries close the alert. |
| `splunk-oncall` | `url` (REST endpoint with routing key) |
| `splunk` | `url` (HTTP Event Collector), `token`, `index`, `sourcetype` |
| `servicenow` | `url` (instance), `username`, `password`. Events go to Event Management, keyed per alert so recoveries clear them. |
| `alertmanager` | `url` |
| `alerta` | `url` (API), `api_key`, `environment` |
| `dynatrace` | `url` (environment), `token` (scope `events.ingest`), `entity_selector`, `event_type` |
| `ilert` | `integration_key`, `url`. Recoveries resolve the alert. |
| `awssns` | `topic_arn`, `region` (default: from the ARN), `access_key`/`secret_key` or `profile`; without keys the AWS environment variables, `~/.aws/credentials` or the instance/task role are used |
| `kafka` | `url` (REST proxy topic URL, v2 or v3), `username`, `password` |
| `ntfy` | `server`, `topic`, `token` |
| `gotify` | `server`, `token` |
| `pushover` | `token`, `user` |
| `pushbullet` | `access_token`, `recipients` (emails and `#channel` tags; empty: your own devices), `source_device` |
| `prowl` | `api_key` (several, comma separated) |
| `twilio` | `account_sid`, `auth_token`, `from`, `to` |
| `messagebird` | `access_key`, `originator`, `recipients` |
| `kavenegar` | `api_key`, `sender`, `receptors` |
| `smseagle` | `url`, `access_token`, `recipients`, `message_type` (`sms`, `mms`, `ring`, `tts`, `tts_advanced`), `duration`, `voice_id` |
| `smstools3` | `recipients`, `spool_dir` (default `/var/spool/sms/outgoing`). Config file only. |
| `syslog` | `targets`: Netdata's `[[facility.level][@host[:port]]/]prefix`, space separated (empty: the local syslog); `facility` (default `local6`), `format` (`rfc3164`, `rfc5424`), `protocol` (`udp`, `tcp`). Levels follow the status: crit, warning, info. |
| `email` | `host`, `port`, `username`, `password`, `from`, `to`, `tls` (`starttls`, `tls`, `none`) |
| `exec` | `command`: runs with the event as JSON on stdin and `ALERT_*` variables. Config file only. |

Netdata's HipChat and Fleep methods are not offered: both services have shut down.

## Mobile push

The dashboard installs as an app (Android, iPhone and iPad, desktop Chrome, Edge, Firefox and Safari) and sends alerts to it as push notifications. Vitals talks to the browser vendors' push services directly with the open Web Push standard, so there is nothing to register, no API key and no Vitals service in the middle; notifications are encrypted end to end, and the push service only sees a sealed blob.

1. Open the dashboard over **HTTPS** (browsers only allow push on secure pages; `http://localhost` also works for testing).
2. On an **iPhone or iPad** (iOS 16.4 or later), first add the dashboard to the Home Screen with *Share → Add to Home Screen* and open it from there. Android and desktop browsers can push from a normal tab, and also offer *Install app*.
3. Go to *Settings → Push notifications* and press *Enable on this device*. *Send test* checks the whole path.

Each user manages their own devices. Per device you choose what it gets: **All alerts**, **Critical only** (a node going to or leaving critical) or **Paused**, and optionally which nodes (`db* !db-test`). Critical alerts are sent with high urgency and stay on screen until dismissed; tapping a notification opens the alert in the dashboard. Deliveries appear in the notification history next to the other channels, and devices whose subscription has expired are removed on their own.

```yaml
push:
  # Contact for the push services, sent with every push (VAPID "sub"): a
  # mailto: address or an https: URL. Default: web.public_url when it is
  # https, else mailto:vitals@<hostname>.
  subject: "mailto:ops@example.com"
  # Push services devices may register with. Empty means the default list:
  # Google (Chrome, Samsung Internet, Opera and other Chromium browsers),
  # Mozilla (Firefox), Apple (Safari) and Microsoft (Edge on Windows).
  # "*" allows any https endpoint.
  services: []
```

The keys that identify this agent to the push services (VAPID) are created on first start and kept in the state file; agents with different state files have different keys, so devices subscribe to each one separately.

## Machine learning

For each dimension Vitals trains a small k-means model (k=2) on six features (the value's differences, smoothed, with lagged copies) over the last `train_window` (6h by default), and retrains every `retrain_every` (3h; sooner while it has less history than that), training at most `train_per_second` models a second (10) so the work is spread out. A sample is flagged anomalous when its distance to the nearest cluster centre reaches `threshold` (0.99) of the range of distances seen in training, i.e. it looks unlike almost anything in the recent history. Anomaly bits are stored with the samples, so anomaly rates are available at every tier and for every past window. Isolated flags are normal; real incidents show up as many metrics turning anomalous together, which the node anomaly rate and the advisor surface. Models train from the stored history, so they resume right after a restart. Set `ml.enabled: false` to turn it off.

## AI troubleshooting and reports

The **AI assistant** page is a chat that investigates your infrastructure the way an engineer would: it lists the nodes, checks raised alerts and their history, reads metrics over any window, ranks anomalies, runs metric correlations around an incident, and (with your permissions) looks at processes, network connections, logs and systemd units on any node. It shows each step it takes, then explains what it found, how sure it is and what to do, with commands. Its tools are read-only.

Start a conversation from the page, or with **Ask AI** on an alert, on any chart's menu, in the anomaly advisor and after a correlation run: the question then carries the node, chart, alert and time window. Conversations are saved per user and can be continued, downloaded as Markdown or deleted.

**Reports** (the *Reports* tab) write a standalone document about a period:

| Report | Covers |
|---|---|
| Infrastructure summary | node status, alerts, anomalies, resource peaks, incidents, recommendations |
| Performance optimization | CPU, memory, storage, network and application bottlenecks, ranked by impact, with the changes to make |
| Capacity planning | usage, growth per day and time until disks, memory, CPU, bandwidth or limits run out |
| Anomaly analysis | what the ML models flagged, grouped into incidents, with likely causes |
| Alert review | noisy, flapping and stuck alerts with tuning suggestions (config lines), and missing alerts |

Generate one for any period and set of nodes, or **schedule** it daily, weekly or monthly (managers, in the UI or in `vitals.yaml`). Scheduled reports are shared with everyone who may use the assistant, and can be sent to notification channels: email, Slack, Mattermost, Rocket.Chat, Discord, Teams, Google Chat, Flock, Telegram, Matrix, ntfy, Gotify, Pushover, Pushbullet, webhooks and scripts. A follow-up question on a report continues in your own copy.

### Setting it up

The assistant needs a model. With **Claude** (the default, `claude-opus-5-5`), add an API key from the [Claude Console](https://console.anthropic.com/) in *Settings → AI*, as `ai.api_key` in `vitals.yaml`, or as `ANTHROPIC_API_KEY` in the agent's environment:

```yaml
ai:
  api_key: sk-ant-...
  effort: high            # low | medium | high | xhigh | max: how thoroughly it investigates
  daily_tokens: 2000000   # optional budget for all users (0 = unlimited)
  min_role: viewer        # who may use it: viewer | manager | admin
```

To keep everything on your own hardware, point it at any **OpenAI-compatible server** with a model that supports tool calling (Ollama, vLLM, LM Studio, llama.cpp server):

```yaml
ai:
  provider: openai-compatible
  base_url: http://127.0.0.1:11434/v1   # Ollama
  model: qwen3:32b
```

Settings saved in the dashboard take precedence over the file (*Reset to config file* removes them); the API key is never sent back to the browser.

**What leaves the machine.** With Claude, your questions and the monitoring data the assistant reads (metric values, alert details, and process lists or log lines if it runs functions) are sent to Anthropic's API. Turn off *functions* to keep it to metrics and alerts, or use a local model to send nothing anywhere. If Claude declines a request, the API retries it on a fallback model in the same call (server-side fallbacks are enabled), and the answer says so.

### MCP server

`/mcp` serves the same read-only tools over the [Model Context Protocol](https://modelcontextprotocol.io/) (Streamable HTTP), so AI clients you already use can query every node through this agent. No model or API key is needed on the agent. Create an API token in *Settings → API tokens*; the token's role applies (viewers and above may run functions).

```sh
# Claude Code
claude mcp add --transport http vitals http://parent:19990/mcp --header "Authorization: Bearer <token>"
```

Clients that only speak stdio (such as Claude Desktop) can use the bridge built into the binary:

```json
{ "mcpServers": { "vitals": { "command": "vitals", "args": ["mcp", "-url", "http://parent:19990/mcp"], "env": { "VITALS_TOKEN": "<token>" } } } }
```

Set `ai.mcp.enabled: false` to turn the endpoint off.

## Collecting more

- **Built in**: `/proc` and `/sys` (CPU, interrupts, memory, PSI, disks, filesystems, network, TCP/UDP, sockets, softnet, conntrack, entropy, ZFS ARC), applications and users, cgroups v2 and v1 (Docker, Podman, Kubernetes/CRI, LXC, systemd services), hardware sensors and batteries.
- **Service collectors** (auto-detected on localhost, or configured): nginx, Apache, Redis, Memcached, HTTP checks, TCP port checks, TLS certificate expiry, DNS queries.
- **Prometheus**: scrape any `/metrics` endpoint; counters become rates, each metric family becomes a chart, and each histogram a heatmap of its buckets.
- **External plugins**: Netdata's collectors, and any executable named `*.plugin` that speaks Netdata's plugins.d text protocol on stdout. See [`examples/plugins/example.plugin`](examples/plugins/example.plugin) and the next section.

## Netdata collectors

Vitals runs Netdata's external plugins as Netdata does, so the collectors you already use keep working: go.d.plugin (MySQL, PostgreSQL, Redis, nginx, SNMP, Kubernetes, ...), python.d.plugin, charts.d.plugin, ebpf.plugin, systemd-journal.plugin, network-viewer.plugin, ipmi.plugin and your own `*.plugin` programs.

**Getting the plugins.** Vitals looks for them where Netdata installs them (distribution packages, `/opt/netdata`, `/usr/local`). If Netdata is already installed, stop the agent so the collectors do not run twice (`systemctl disable --now netdata`) and Vitals takes over its plugins and configuration. Without Netdata, install the **plugin pack**: just Netdata's plugins, all of them or the ones you pick.

```sh
./packaging/netdata-plugins.sh --list                    # what each plugin collects, and its size
sudo ./packaging/netdata-plugins.sh --only go.d,python.d # just these (or: sudo ./packaging/install.sh --with-plugins=go.d,python.d)
sudo ./packaging/netdata-plugins.sh                      # all of them; add a version to pin one, e.g. v2.13.0
```

This downloads Netdata's official static build from Netdata's GitHub releases, checks its SHA-256, and unpacks the chosen plugins and their stock configuration into `/opt/vitals/netdata`, without running Netdata's installer. Vitals picks them up within a minute. Run it again to upgrade: it keeps the same plugins (`--only all` brings in the rest) and your configuration in `/opt/vitals/netdata/etc/netdata`. With Docker, set `VITALS_NETDATA_PLUGINS` in [`compose.yaml`](compose.yaml) to `go.d` (or `all`) and the container does this at start, into its data volume (see [Docker](#docker)); to build them into the image instead, set `NETDATA_PLUGINS` in [`compose.build.yaml`](compose.build.yaml) or run `docker build --build-arg NETDATA_PLUGINS=go.d .`. Nothing from Netdata is part of Vitals itself; the plugins are GPL-3.0 software from Netdata.

| Plugin | What it collects | Size |
|---|---|---|
| `go.d` | 100+ collectors: MySQL, PostgreSQL, MongoDB, Redis, nginx, Apache, HAProxy, RabbitMQ, Kafka, Elasticsearch, SNMP devices, Kubernetes, Docker, DNS, TLS certificates, SMART, NVMe... | 210 MB |
| `python.d` | The Python collectors not yet in go.d (needs `python3`) | 1 MB |
| `charts.d` | Shell collectors, including your own (needs `bash`) | 1 MB |
| `apps` | Processes by application, user and group (runs only with Vitals' own `collectors.apps` off) | 8 MB |
| `ebpf` | eBPF kernel monitoring: syscalls, file, socket, cache and process activity | 87 MB |
| `ebpf-go` | The newer Go eBPF collector, with DNS flow records | 7 MB |
| `systemd-journal` | Netdata's journal explorer function, including remote journals (Vitals has its own Logs page) | 10 MB |
| `network-viewer` | The network-connections function: every socket with its process | 17 MB |
| `debugfs` | Memory fragmentation, zswap, power supplies | 5 MB |
| `nfacct` | Netfilter accounting and connection tracking | 3 MB |
| `perf` | CPU hardware and software performance counters | 3 MB |
| `slabinfo` | Kernel slab allocator (off unless enabled) | 3 MB |
| `ipmi` | IPMI hardware sensors and the system event log | 17 MB |
| `ioping` | Disk latency probes (needs `bash`) | 1 MB |
| `scripts.d` | Nagios-style check scripts as charts and alerts | 16 MB |
| `otel` | OpenTelemetry metrics and logs receiver | 124 MB |
| `netflow` | NetFlow, IPFIX and sFlow, with IP country and ASN databases | 215 MB |
| `dem` | Digital experience monitoring: real-user metrics, browser journeys, Lighthouse | 160 MB |

Every install also keeps Netdata's stock alerts and shared configuration (about 2 MB). All of them together come to about 770 MB; `go.d` alone, the one most people want, is about 225 MB.

**Configuring collectors.** Exactly as for Netdata: `go.d/*.conf`, `python.d/*.conf`, `charts.d/*.conf` in the Netdata configuration directory (`/etc/netdata`, `/opt/netdata/etc/netdata`, `/opt/vitals/netdata/etc/netdata`, or in the container `/var/lib/vitals/netdata-plugins/etc/netdata`). `[plugins]` and `[plugin:NAME]` in `netdata.conf` are honoured; the `plugins:` section of `vitals.yaml` overrides them (enable or disable a plugin, its frequency, extra arguments).

**What works:**

- The whole plugins.d protocol: charts and dimensions with every algorithm, chart and host labels, float values, counter wrap-around, obsolete charts (removed after an hour), `TRUST_DURATIONS`, `DISABLE` and `EXIT`.
- Variables (`VARIABLE`) are usable in Vitals alerts, e.g. `warn: $this > $max_connections * 0.8`.
- Virtual nodes (`HOST_DEFINE`): SNMP devices and other remote systems a plugin monitors appear as nodes of their own, stream to parents, and go stale when the plugin stops reporting them.
- Functions: whatever a plugin registers (database top queries, running queries, deadlock and error details, `systemd-journal`, `network-connections`, ...) appears on the Functions page with its tables, filters and selectors, on the local node and through parents.
- Collector jobs (dynamic configuration): go.d waits for the agent to confirm each job before collecting; Vitals confirms them and lists every job in *Settings → Plugins* with its status. Add a job (pick the module, fill in a form built from the plugin's own schema, *Test* it against the service first), edit one, see it as YAML, enable, disable, restart or remove it. Jobs you add or change there are kept in `<data_dir>/netdata/dyncfg` and given back to the plugin when it restarts, as Netdata does.
- Netdata's restart rules: a plugin that exits after collecting is restarted, one that fails before producing anything, or keeps failing, is disabled with its last log lines shown.
- The environment Netdata gives plugins (`NETDATA_USER_CONFIG_DIR`, `NETDATA_STOCK_CONFIG_DIR`, `NETDATA_LIB_DIR`, `NETDATA_HOST_PREFIX`...). Their state lives in `<data_dir>/netdata`.

**Differences.** Jobs in `.conf` files can be edited from the dashboard, but the change is kept by Vitals, not written back to the file. apps.plugin is off while Vitals' own applications collector (`collectors.apps`) is on, since both draw the same charts. Netdata's `health.d` alerts for the plugins' charts are loaded too (see [Alerts](#alerts)).

## Exporting

```yaml
exporting:
  - name: graphite
    type: graphite              # graphite | opentsdb | opentsdb-http | influxdb | json | prometheus-remote-write | kinesis | pubsub | mongodb
    destination: 10.0.0.10:2003
    every: 10s
    charts: 'system.* disk.*'
```

| Type | Destination and settings |
|---|---|
| `graphite` | `host:port` (plaintext over TCP), or an `http(s)://` URL to POST the same lines. With `send_labels`, labels become Graphite tags (`;key=value`). |
| `opentsdb`, `opentsdb-http` | `host:port` for the telnet protocol; a URL (or the `-http` type) for `/api/put`. Labels become tags. |
| `influxdb` | URL; v1 with `database`, `username`, `password`, or v2 with `org`, `bucket`, `token`. |
| `json` | `host:port` for one JSON object per line over TCP, or a URL to POST a JSON array. |
| `prometheus-remote-write` | URL; `headers`, `username`/`password` or `token`. |
| `kinesis` | `stream`, `region`, `access_key`/`secret_key` (or the AWS environment, `~/.aws/credentials`, the ECS task role or the EC2 instance role). Records are JSON, batched by PutRecords. |
| `pubsub` | `project`, `topic`, `credentials_file` (a service-account key; without one, the GCE/GKE metadata server). Messages hold JSON arrays. |
| `mongodb` | a `mongodb://` or `mongodb+srv://` URI (SCRAM-SHA-256/SHA-1, `tls=true`, `authSource`), `database` (default `vitals`), `collection` (default `metrics`). One document per sample. |

Every exporter also takes `prefix`, `hosts` and `charts` (patterns), `data_source` (`average`, `sum` or `as-collected`), `send_labels`, `buffer_on_failures` (samples of this many failed cycles are kept and sent with the next; default 10) and `timeout`. The *Agent* settings page shows each exporter's samples sent, buffered and dropped, and its last error.

`GET /api/v1/allmetrics?format=prometheus` exposes the latest values of every node in Prometheus format (`format=json` and `format=shell` also work). Netdata's own form, `/netdata/api/v1/allmetrics?format=prometheus_all_hosts`, works too (see [Netdata API](#netdata-api)).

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
| `GET push`, `POST push/devices`, `DELETE push/devices/{id}`, `POST push/devices/{id}/test` | push: the agent's public key and your devices (`?all=1` lists everyone's, for admins); `POST push/devices` takes the browser's `PushSubscription` JSON plus `name`, `alerts` (`all`, `critical`, `off`) and `hosts` |
| `GET/POST/DELETE dashboards` | custom dashboards |
| `GET functions?host=`, `GET function?host=&name=&…` | functions |
| `GET plugins`, `POST plugins/{name}/restart`, `POST plugins/config?id=&cmd=` | external plugins and their collector jobs (`cmd`: `get`, `enable`, `disable`, `restart`, `schema`...) |
| `GET/POST/DELETE users`, `GET/POST/DELETE tokens`, `GET audit` | administration |
| `GET ai/status`, `POST ai/chat`, `POST ai/reports` | the assistant; `chat` and `reports` answer with server-sent events (`start`, `thinking`, `text`, `tool_start`, `tool_end`, `notice`, then `done` or `error`) |
| `GET ai/conversations?kind=`, `GET/DELETE ai/conversations/{id}` | saved conversations and reports |
| `GET/POST/DELETE ai/settings`, `GET/POST ai/schedules`, `DELETE ai/schedules/{id}`, `POST ai/schedules/{id}/run` | assistant settings (admin) and report schedules (manager) |
| `POST /mcp` (outside `/api/v1`) | MCP server (JSON-RPC: `initialize`, `tools/list`, `tools/call`, `ping`) |
| `GET allmetrics`, `GET badge.svg?host=&chart=` or `&alarm=` | Prometheus export, embeddable SVG badges |

## Netdata API

Tools written for Netdata talk to Vitals through a copy of Netdata's agent API. It is always served under `/netdata/` on the dashboard port (`http://vitals:19990/netdata/api/v1/info`). To serve it where those tools expect Netdata, at the root of its own port, set:

```yaml
netdata_api:
  listen: ":19999"   # or VITALS_NETDATA_API_LISTEN=:19999
```

Nodes streamed to the agent are reached the way Netdata does it, with a `/host/<hostname or guid>/` prefix: `/host/db1/api/v1/data?chart=system.cpu`.

| Endpoint | Notes |
|---|---|
| `v1/info`, `charts`, `chart`, `contexts`, `context` | as Netdata describes them |
| `v1/data` | `after`/`before` (values under 3 years are relative, as in Netdata), `points`, `gtime`, `group` (`average`, `min`, `max`, `sum`, `median`, `percentile95`, `trimmed-mean`, `stddev`, `cv`, `ses`, `des`, `incremental_sum`, `countif` with `group_options`...), `dimensions` (patterns), `tier`, `options` (`jsonwrap`, `flip`, `percentage`, `abs`, `null2zero`, `nonzero`, `min2max`, `seconds`, `ms`, `objectrows`, `match-ids`, `match-names`, `anomaly-bit`) and `format` (`json`, `jsonp`, `csv`, `tsv`, `csvjsonarray`, `ssv`, `ssvcomma`, `array`, `html`, `markdown`, `datatable`, `datasource`) |
| `v1/allmetrics` | `format=prometheus`, `prometheus_all_hosts`, `json`, `shell`; `prefix`, `timestamps=no` |
| `v1/alarms`, `alarms_values`, `alarm_log`, `alarm_count`, `alarm_variables` | alert state and history |
| `v1/badge.svg` | the same badges as Vitals' own |
| `v1/functions`, `v1/function?function=processes` | functions, with tables in Netdata's format (viewer role) |
| `v1/weights`, `metric_correlations` | `method=ks2`, `volume`, `anomaly-rate` or `value` |
| `v1/manage/health` | `cmd=RESET`, `SILENCE ALL`, `DISABLE ALL`, `SILENCE`, `DISABLE` (with `alarm`, `template`, `context`, `host`) and `LIST`. Needs the manager role: send an API token as `X-Auth-Token` or `Authorization: Bearer`. These become Vitals silences named "netdata-api: ..."; `DISABLE` mutes notifications like `SILENCE` (alerts keep being evaluated), and `RESET` removes only the silences made here. |
| `v1/registry`, `aclk`, `ml_info` | answered so that Netdata's dashboard code starts |
| `v2/info`, `versions`, `nodes`, `node_instances`, `contexts`, `q`, `alerts`, `alert_transitions`, `functions`, `function`, `weights`, `badge.svg` | Netdata 2.x's API (also as `/api/v3/...`) |
| `v2/data` | `contexts`/`scope_contexts`, `nodes`/`scope_nodes`, `instances`, `dimensions`, `group_by` (`dimension`, `node`, `instance`), `aggregation`, `time_group`, in Netdata's `json2` format or any of the v1 formats |

Reads follow `auth.anonymous_read`, like the dashboard. Netdata Cloud features (claiming, ACLK) are not emulated.

## Security

- With `auth.enabled` (the default) every change needs a signed-in user. Roles: **viewer** (metrics and Functions, which can show process command lines and logs), **manager** (also alerts, silences, notifications, dashboards), **admin** (also users, tokens, nodes). `anonymous_read: false` requires a login to see anything.
- The AI assistant and MCP tools are read-only. They run functions with the permissions of the person (or token) asking, and reading logs through them is recorded in the audit log. Who may use the assistant is set by `ai.min_role`; conversations are private to their owner.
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
internal/health       alert expressions, evaluation, log, Netdata health.d reader
internal/pattern      simple patterns (Netdata matching rules)
internal/notify       notification integrations
internal/ai           AI assistant: tools, Claude and OpenAI-compatible providers, reports, MCP server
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

Linux is the only supported platform for system collection (the agent itself builds anywhere Go does). There is no single sign-on (OIDC/SAML), no Windows or macOS collectors and no native mobile app (the dashboard installs as a web app with push notifications instead); eBPF metrics come from Netdata's ebpf.plugin. Kubernetes is covered through cgroups and Prometheus scraping, without dedicated kube-state collectors.

## License

Vitals is free software under the [GNU Affero General Public License, version 3](LICENSE) (`AGPL-3.0-only`). You may use, study, change and share it. If you run a modified version as a service for others, you must offer them its source code too, so improvements stay open.

Third-party code keeps its own license: uPlot (MIT) is vendored in the dashboard, and the Go dependencies are MIT, BSD or Apache-2.0 licensed. Netdata's plugins (GPL-3.0-or-later) are not part of Vitals: the plugin pack downloads them from Netdata's releases when you install it.
