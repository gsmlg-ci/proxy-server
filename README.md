# proxy-server

[![Build](https://github.com/gsmlg-ci/proxy-server/actions/workflows/release.yml/badge.svg)](https://github.com/gsmlg-ci/proxy-server/actions/workflows/release.yml)

A PAC (Proxy Auto-Configuration) server and passwordless HTTP/HTTPS proxy relay written in Go. It embeds `gfwlist.txt` into the binary, generates PAC rules at runtime with optional external overrides, and routes PAC-matched traffic to an authenticated upstream HTTPS/HTTP proxy while sending other traffic direct.

Docker image published to:
- `docker.io/gsmlg/proxy-server`
- `ghcr.io/gsmlg-dev/proxy-server`

## Usage

```bash
# From Docker Hub
docker pull gsmlg/proxy-server:latest

# From GitHub Container Registry
docker pull ghcr.io/gsmlg-dev/proxy-server:latest

# Run with default settings (listens on :1080, proxy PROXY 127.0.0.1:3128)
docker run -d -p 1080:1080 gsmlg/proxy-server:latest

# Run with custom proxy
docker run -d -p 1080:1080 gsmlg/proxy-server:latest -s "SOCKS5 127.0.0.1:1080" -h ":1080"

# Run with custom domain lists
docker run -d -p 1080:1080 \
  -v $(pwd)/domains.txt:/data/domains.txt:ro \
  -v $(pwd)/noproxy.txt:/data/noproxy.txt:ro \
  gsmlg/proxy-server:latest -d /data/domains.txt -n /data/noproxy.txt

# Run as both PAC server (:1080) and passwordless HTTP/HTTPS proxy relay (:3128)
# PAC-matched domains are forwarded to the authenticated upstream HTTPS proxy; all others go direct
docker run -d -p 1080:1080 -p 3128:3128 \
  -e UPSTREAM_PROXY="https://username:password@upstream.example.com:443" \
  gsmlg/proxy-server:latest -h ":1080" -l ":3128" -s "PROXY 127.0.0.1:3128"

# Run with TOML config file
proxy-server --config /path/to/config.toml

# Or place the config at $XDG_CONFIG_HOME/proxy-server/config.toml (default: ~/.config/proxy-server/config.toml)
proxy-server
```

### TOML Configuration

See [`config.toml.example`](config.toml.example) for a full example:

```toml
[pac]
listen = ":1080"
proxy = "PROXY 127.0.0.1:3128"
gfwlist = "gfwlist.txt"
domains = "domains.txt"
noproxy = "noproxy.txt"

[log]
output = "stdio"    # "stdio" (info->stdout, warn/error->stderr), "stderr", "stdout"/"-", "off", file path, or comma-separated targets
# format = "console" # "console" (Squid-style) or "json"; default: console for stdio, json for files
level = "info"      # "debug", "info", "warn", or "error"
max_size_mb = 50    # lumberjack max size in MB before rotation
max_backups = 5     # max rotated backup files to retain
max_age_days = 14   # max days to retain rotated backups
compress = false    # gzip compress rotated backups

[proxy]
listen = ":3128"
upstream = "https://upstream.example.com:443"
protocol = "auto" # auto (h2/h1 ALPN), h1, h2, or h3 (or use h2:// / h3:// in upstream)
username = "your-username"
password = "your-password"
insecure = false
pac_routing = true

# Optional: route proxy access logs separately (omitted fields inherit [log])
# [proxy.log]
# output = "~/.local/state/proxy-server/proxy-access.log"
# format = "json"
# level = "info"
```

Precedence order (lowest to highest): built-in defaults < TOML config < environment variables (`UPSTREAM_PROXY`, `UPSTREAM_PROTOCOL`, `UPSTREAM_INSECURE`, `PROXY_PAC_ROUTING`, `LOG_*`, `PROXY_LOG_*`) < explicit CLI flags.

### CLI Flags

| Flag | Default | Description |
|------|---------|-------------|
| `--config` | `$XDG_CONFIG_HOME/proxy-server/config.toml` (`~/.config/proxy-server/config.toml`) | Path to TOML config file (skipped silently if default path does not exist) |
| `-h` | `:1080` | PAC server listen address |
| `-l` | `:3128` | Local HTTP/HTTPS proxy listen address (started when upstream is configured) |
| `-u` | `$UPSTREAM_PROXY` | Upstream proxy URL (`https://`, `http://`, `h2://`, or `h3://`, e.g. `https://user:pass@host:443`) |
| `-proto` | `auto` (`$UPSTREAM_PROTOCOL`) | Upstream protocol: `auto` (`h2`/`h1` ALPN), `h1`, `h2`, or `h3` |
| `-k` | `$UPSTREAM_INSECURE` | Skip TLS certificate verification for upstream HTTPS proxy (`false` by default) |
| `-r` | `true` (`$PROXY_PAC_ROUTING`) | Route only PAC-matched domains via upstream; send unmatched/`noproxy` traffic direct |
| `-s` | `PROXY 127.0.0.1:3128` | Proxy server address |
| `-g` | `gfwlist.txt` | Path to gfwlist source file (base64 or plain text). Falls back to embedded list when default file is missing |
| `-d` | `domains.txt` | Path to extra proxy domains file (one domain per line). Skipped if file does not exist |
| `-n` | `noproxy.txt` | Path to noproxy domains file (one domain per line). Matched domains always go DIRECT. Skipped if file does not exist |
| `-p` | `false` | Print parsed hosts and exit |
| `-log` | `stdio` (`$LOG_OUTPUT`) | Global zap log output: `stdio` (`debug`/`info` -> `stdout`, `warn`/`error` -> `stderr`), `stderr`, `stdout`/`-`, `off`, file path, or comma-separated targets (files auto-rotate with lumberjack) |
| `-log-format` | auto (`console` for stdio, `json` for files; `$LOG_FORMAT`) | Global log format: `console` (Squid-style) or `json` |
| `-log-level` | `info` (`$LOG_LEVEL`) | Global log level: `debug`, `info`, `warn`, or `error` |
| `-proxy-log` | inherits `-log` (`$PROXY_LOG_OUTPUT`) | Override proxy access log output (e.g. write access logs to a dedicated file or `stdout`) |
| `-proxy-log-format` | inherits `-log-format` (`$PROXY_LOG_FORMAT`) | Override proxy access log format (`console` or `json`) |
| `-proxy-log-level` | inherits `-log-level` (`$PROXY_LOG_LEVEL`) | Override proxy access log level (`debug` also logs `connect open` events) |

### Logging (`zap` + `lumberjack`)

All server, PAC, and proxy relay logs use structured [`go.uber.org/zap`](https://pkg.go.dev/go.uber.org/zap) logging with automatic file rotation via [`lumberjack.v2`](https://pkg.go.dev/gopkg.in/natefinch/lumberjack.v2):

- **Stdio or file**: Set `output` to `stdio` (default: routes `debug`/`info` to `stdout` and `warn`/`error` to `stderr`), `stderr`, `stdout` (or `-`), `off`, a file path (supports `~/`), or a comma-separated list like `stdio,~/.local/state/proxy-server/proxy-server.log`.
- **Two formats (`console` and `json`)**: When `format` is omitted (or `auto`), stdio targets default to **`console`** (Squid-style single-line output: `<ts> <LEVEL> [proxy] <dur> <client> <ROUTE>/<status> <tx>/<rx> <METHOD> <target> proto=... rule=...`) and file targets default to **`json`** (full-line JSON Lines). Either format can be explicitly forced via `format` / `-log-format` / `-proxy-log-format`.
- **Dedicated proxy access log**: By default, proxy access logs inherit `[log]`. Set `[proxy.log]` (or `-proxy-log` / `PROXY_LOG_*`) to split proxy traffic logs into their own file or `stdout` JSON stream (e.g. `proxy-server -log stderr -proxy-log stdout -proxy-log-format json | jq`).
- **Proxy log fields**: Each completed HTTP request or `CONNECT` tunnel logs `method`, `target`, `route` (`upstream`/`direct`), `proto` (`direct`/`h1`/`h2`/`h3`), `rule` (`noproxy`/`custom`/`gfwlist`/`default`/`all`), `status`, `tx`/`rx` byte counts, `dur`, and `client`. Setting level to `debug` additionally logs `connect open` when a tunnel is established.
- **Rotation**: File targets automatically rotate based on `max_size_mb` (default `50`), `max_backups` (default `5`), `max_age_days` (default `14`), and `compress` (default `false`) — also configurable via `LOG_MAX_SIZE_MB` / `LOG_MAX_BACKUPS` / `LOG_MAX_AGE_DAYS` / `LOG_COMPRESS` (and `PROXY_LOG_*` equivalents). Sending `SIGHUP` forces an immediate rotation.

### Upstream Protocols (`h1` / `h2` / `h3`)

When connecting to an HTTPS upstream proxy, `proxy-server` supports HTTP/1.1 (`h1`), HTTP/2 (`h2`), and HTTP/3 over QUIC (`h3`):

- **`auto` (default)**: Negotiates `h2` or `http/1.1` over TCP TLS ALPN. It does **not** automatically switch to `h3` (UDP/QUIC).
- **`h2`**: Multiplexes HTTP requests and `CONNECT` tunnels over a single TLS HTTP/2 connection (`NextProtos: ["h2"]`).
- **`h3`**: Multiplexes HTTP requests and `CONNECT` tunnels over QUIC/HTTP3 (UDP). Must be enabled explicitly.

#### How to configure `h3`

Choose any of the following methods:

1. **TOML config file** (`~/.config/proxy-server/config.toml` or `--config`):

   ```toml
   [proxy]
   listen = ":3128"
   upstream = "https://upstream.example.com:443"
   protocol = "h3"
   username = "your-username"
   password = "your-password"
   ```

   Or specify the `h3://` scheme directly in `upstream`:

   ```toml
   [proxy]
   listen = ":3128"
   upstream = "h3://upstream.example.com:443"
   username = "your-username"
   password = "your-password"
   ```

2. **CLI flags**:

   ```bash
   proxy-server -u "h3://user:pass@upstream.example.com:443"
   # or
   proxy-server -u "https://user:pass@upstream.example.com:443" -proto h3
   ```

3. **Environment variables** (e.g. Docker):

   ```bash
   docker run -d -p 1080:1080 -p 3128:3128 \
     -e UPSTREAM_PROXY="https://user:pass@upstream.example.com:443" \
     -e UPSTREAM_PROTOCOL="h3" \
     gsmlg/proxy-server:latest -h ":1080" -l ":3128" -s "PROXY 127.0.0.1:3128"
   ```

> **Notes for `h3`:**
> - Ensure your upstream proxy server listens for **HTTP/3 over UDP/QUIC** on the same port and that firewalls/security groups allow **UDP** traffic on that port.
> - On startup, check the log line for `protocol=h3` to confirm HTTP/3 is active.
> - On macOS with `launchctl`, restart after editing `config.toml`:
>   ```bash
>   launchctl kickstart -k gui/$(id -u)/com.gsmlg.proxy-server
>   ```

### Domain Files

Both `domains.txt` and `noproxy.txt` use the same format — one domain per line:

```
example.com
sub.example.org
```

- `example.com` matches `example.com` and all subdomains (e.g. `www.example.com`)
- Lines starting with `!` or `[` are treated as comments and ignored

#### TLD, IP & CIDR Matching

You can match entire TLDs by prefixing with a dot, or match IPv4/IPv6 addresses and CIDR subnets directly:

```
.ai
.dev
10.0.0.0/8
192.168.0.0/16
172.16.0.0/12
fd00::/8
```

- `.ai` matches **all** `.ai` domains (e.g. `x.ai`, `foo.bar.ai`)
- `10.0.0.0/8` / `192.168.0.0/16` / `fd00::/8` match matching IP literals in both the generated PAC and the local proxy router

#### Evaluation Order

1. **noproxy.txt** is checked first — matched domains always return `DIRECT`
2. **domains.txt** (custom proxy domains) is checked next
3. **gfwlist** domains are checked last
4. Everything else returns `DIRECT`

Both `domains.txt` and `noproxy.txt` support **auto-reload** — changes are picked up automatically within a few seconds without restarting the server.

## Build

```bash
# Download latest gfwlist.txt and build binary
make download && make build

# Install proxy-server binary to ~/.local/bin/proxy-server
make install

# Build Docker image
docker build -t gsmlg/proxy-server .
```

> **Note:** `gfwlist.pac` is generated from upstream gfwlist — do not hand-edit it.
> Run `make update-gfwlist` to regenerate.

## macOS Setup (`launchctl`)

### 1. Install binary

```bash
make install
# Installs to ~/.local/bin/proxy-server
```

### 2. Create config file

Create `~/.config/proxy-server/config.toml` (with `chmod 600` to protect upstream credentials):

```bash
mkdir -p ~/.config/proxy-server ~/.local/state/proxy-server
cp config.toml.example ~/.config/proxy-server/config.toml
chmod 600 ~/.config/proxy-server/config.toml
```

Edit `~/.config/proxy-server/config.toml` with your upstream HTTPS proxy and credentials:

```toml
[pac]
listen = ":1080"
proxy = "PROXY 127.0.0.1:3128"
gfwlist = "gfwlist.txt"
domains = "domains.txt"
noproxy = "noproxy.txt"

[proxy]
listen = ":3128"
upstream = "https://upstream.example.com:443"
username = "your-username"
password = "your-password"
insecure = false
```

Optional custom domain rules can also be placed in `~/.config/proxy-server/domains.txt` and `~/.config/proxy-server/noproxy.txt` (auto-reloaded without restarting).

### 3. Create LaunchAgent plist

You can generate and validate both `config.toml` (if missing) and `~/Library/LaunchAgents/com.gsmlg.proxy-server.plist` from [`com.gsmlg.proxy-server.plist.example`](com.gsmlg.proxy-server.plist.example) with:

```bash
make install-launchd
```

Or create `~/Library/LaunchAgents/com.gsmlg.proxy-server.plist` manually (replace `<USER>` with your macOS username):

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>com.gsmlg.proxy-server</string>
  <key>EnvironmentVariables</key>
  <dict>
    <key>HOME</key>
    <string>/Users/<USER></string>
    <key>XDG_CONFIG_HOME</key>
    <string>/Users/<USER>/.config</string>
  </dict>
  <key>ProgramArguments</key>
  <array>
    <string>/Users/<USER>/.local/bin/proxy-server</string>
  </array>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>WorkingDirectory</key>
  <string>/Users/<USER>/.config/proxy-server</string>
  <key>StandardOutPath</key>
  <string>/Users/<USER>/.local/state/proxy-server/proxy-server.out.log</string>
  <key>StandardErrorPath</key>
  <string>/Users/<USER>/.local/state/proxy-server/proxy-server.err.log</string>
</dict>
</plist>
```

### 4. Manage with `launchctl`

```bash
# Validate plist
plutil -lint ~/Library/LaunchAgents/com.gsmlg.proxy-server.plist

# Load and start service
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.gsmlg.proxy-server.plist

# Restart after editing config.toml
launchctl kickstart -k gui/$(id -u)/com.gsmlg.proxy-server

# Check status and logs
launchctl print gui/$(id -u)/com.gsmlg.proxy-server
tail -f ~/.local/state/proxy-server/proxy-server.err.log

# Stop and unload service
launchctl bootout gui/$(id -u)/com.gsmlg.proxy-server
```

### 5. Configure macOS System Proxy

- **PAC mode** (recommended): System Settings -> Network -> Proxies -> **Automatic Proxy Configuration**, set URL to `http://127.0.0.1:1080/`
- **Global HTTP/HTTPS proxy mode**: set Web Proxy (HTTP) and Secure Web Proxy (HTTPS) to `127.0.0.1:3128` (no authentication required locally)

## Release Artifacts

Pushing to `main` (auto-versioned as `v0.1.<run_number>`) or pushing a `v*` tag (for example `v1.2.3`) triggers the release workflow that:
- builds and uploads binaries for:
  - macOS Intel (`darwin/amd64`)
  - macOS Apple Silicon (`darwin/arm64`)
  - Linux x86_64 (`linux/amd64`)
  - Linux ARM64 (`linux/arm64`)
  - FreeBSD x86_64 (`freebsd/amd64`)
- publishes multi-arch Docker images (`linux/amd64`, `linux/arm64`) to:
  - `docker.io/gsmlg/proxy-server:<tag>` and `:latest`
  - `ghcr.io/gsmlg-dev/proxy-server:<tag>` and `:latest`
