# proxy-server

[![Build](https://github.com/gsmlg-ci/proxy-server/actions/workflows/build.yml/badge.svg)](https://github.com/gsmlg-ci/proxy-server/actions/workflows/build.yml)

`proxy-server` serves a Proxy Auto-Configuration (PAC) file at `http://127.0.0.1:1080/` by default. Clients use the PAC to choose between a proxy and a direct connection. The server generates the file from gfwlist and optional local rules.

Setting an upstream URL also starts a local HTTP proxy on port 3128. It forwards HTTP requests and tunnels HTTPS with `CONNECT`. The relay can authenticate to the upstream on behalf of its clients and uses the same routing rules by default.

## Usage

For a PAC-only setup, point `-s` at an existing proxy reachable from the **client**, such as `PROXY 127.0.0.1:3128` or `SOCKS5 proxy.example.com:1080`. This Docker example assumes an HTTP proxy listens on port 3128 of the client machine.

```bash
docker run -d -p 127.0.0.1:1080:1080 gsmlg/proxy-server:latest -s "PROXY 127.0.0.1:3128"
curl --noproxy '*' --retry 5 --retry-connrefused -fsS http://127.0.0.1:1080/ | sed -n '1p'
```

Set the client's automatic proxy configuration URL to `http://127.0.0.1:1080/`. For clients on another machine, publish the intended host interface and use addresses they can reach for both the PAC URL and the proxy advertised by `-s`.

To run the relay as well, use this command in place of the PAC-only example. Substitute your upstream URL and credentials. Both published ports are bound to loopback for local clients.

```bash
docker run -d -p 127.0.0.1:1080:1080 -p 127.0.0.1:3128:3128 \
  -e UPSTREAM_PROXY="https://username:password@upstream.example.com:443" \
  gsmlg/proxy-server:latest
```

To serve custom rules, place `domains.txt`, `noproxy.txt`, or both in a local `rules/` directory and mount it into the container.

```bash
docker run -d -p 127.0.0.1:1080:1080 \
  -v "$PWD/rules:/data:ro" \
  gsmlg/proxy-server:latest -d /data/domains.txt -n /data/noproxy.txt
```

### TOML Configuration

Run `proxy-server --config /path/to/config.toml` to select a file. With no flag, the server looks in `$XDG_CONFIG_HOME/proxy-server/config.toml`, falling back to `~/.config/proxy-server/config.toml` when `XDG_CONFIG_HOME` is unset. Relative rule paths resolve from the process working directory. The repository includes a [complete example](config.toml.example).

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

Explicit CLI flags override environment variables, which override TOML values and then built-in defaults. Proxy access logs inherit the resolved global log settings before applying their own TOML, environment, and CLI overrides.

### CLI Flags

Use `proxy-server -help` for the full flag listing.

| Flag | Default | Description |
|------|---------|-------------|
| `--config` | `$XDG_CONFIG_HOME/proxy-server/config.toml` (`~/.config/proxy-server/config.toml`) | Path to TOML config file (skipped silently if default path does not exist) |
| `-h` | `:1080` | PAC server listen address |
| `-l` | `:3128` | Local HTTP/HTTPS proxy listen address (started when upstream is configured) |
| `-u` | unset (`$UPSTREAM_PROXY`) | Upstream proxy URL (`https://`, `http://`, `h2://`, or `h3://`, e.g. `https://user:pass@host:443`) |
| `-proto` | `auto` (`$UPSTREAM_PROTOCOL`) | Upstream protocol: `auto` (`h2`/`h1` ALPN), `h1`, `h2`, or `h3` |
| `-k` | `false` (`$UPSTREAM_INSECURE`) | Skip TLS certificate verification for the upstream proxy |
| `-r` | `true` (`$PROXY_PAC_ROUTING`) | Apply PAC rules to relay traffic. With `-r=false`, forward every request received by the relay upstream, including `noproxy` matches. |
| `-s` | `PROXY 127.0.0.1:3128` | Proxy directive returned to PAC clients for matching destinations |
| `-g` | `gfwlist.txt` | Path to gfwlist source file (base64 or plain text). Falls back to embedded list when default file is missing |
| `-d` | `domains.txt` | Optional file of additional proxy rules, one per line |
| `-n` | `noproxy.txt` | Optional file of rules that take priority and select `DIRECT` during PAC routing |
| `-p` | `false` | Print parsed rules and exit |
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

| Upstream URL | Transport |
| --- | --- |
| `http://` | HTTP/1.1 over TCP |
| `https://` | `auto` negotiates HTTP/2 or HTTP/1.1 over TLS. Use `-proto` to select `h1`, `h2`, or `h3` explicitly. |
| `h2://` | HTTP/2 over TLS, with requests and CONNECT tunnels multiplexed on a shared connection |
| `h3://` | HTTP/3 over QUIC. The upstream must accept UDP on the configured port. |

For example, run `proxy-server -u "h3://user:pass@upstream.example.com:443"`. With an `https://` URL, use `protocol = "h3"` in the TOML `[proxy]` section or set `UPSTREAM_PROTOCOL=h3`. The startup log shows the configured protocol. To verify an actual HTTP/3 connection, check a successful upstream request in the proxy access log for `proto=h3`.

### Domain Files

Both `domains.txt` and `noproxy.txt` take one rule per line.

```
example.com
sub.example.org
```

- `example.com` matches `example.com` and all subdomains (e.g. `www.example.com`)
- Lines starting with `#`, `!`, or `[` are treated as comments and ignored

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
- CIDRs match requests to IP literals. Domain names are matched by suffix without resolving them to IPs.

When using IPv6 address or CIDR rules in the generated PAC, include at least one IPv4 address or CIDR rule in either custom file. With IPv6 rules alone, the PAC raises `ReferenceError: ip4 is not defined` during lookup. The relay's Go matcher handles IPv6 rules independently.

#### Evaluation Order

The PAC and the relay's default routing mode use this order.

1. **noproxy.txt** is checked first — matched domains return `DIRECT`
2. **domains.txt** (custom proxy domains) is checked next
3. **gfwlist** domains are checked last
4. Everything else returns `DIRECT`

Both `domains.txt` and `noproxy.txt` support **auto-reload** — changes are picked up automatically within a few seconds without restarting the server.

## Build

From the repository root, use Go 1.26.0 or later and Make. A normal build uses the checked-in `gfwlist.txt`.

```bash
go test -race ./...
make build
./proxy-server -help

# Install proxy-server binary to ~/.local/bin/proxy-server
make install

# Build Docker image
docker build -t gsmlg/proxy-server .
```

`make update-gfwlist` downloads a fresh `gfwlist.txt`. Rebuild to embed the updated list. The server reads `gfwlist.txt` at runtime when present and uses its embedded copy when the default file is missing. It generates the served PAC independently of the checked-in `gfwlist.pac`.

To generate a standalone PAC file from the local list, specify the proxy that its clients should use.

```bash
go run ./cmd/gfwlist2pac -in gfwlist.txt -out proxy.pac -s "PROXY 127.0.0.1:3128"
```

## macOS Setup (`launchctl`)

### Install and configure the LaunchAgent

From the repository root, run the install target.

```bash
make install-launchd
```

It installs the binary in `~/.local/bin/`, copies the example config with mode `0600` if the config is missing, and writes and validates the LaunchAgent plist. [Plist template](com.gsmlg.proxy-server.plist.example)

Before loading the service, edit `~/.config/proxy-server/config.toml`. Replace the example upstream and credentials to enable the relay, or omit `upstream`, `username`, and `password` for PAC-only operation. The LaunchAgent uses this directory as its working directory, so the default `domains.txt` and `noproxy.txt` paths point here.

### Manage with `launchctl`

```bash
# Load and start the service for the current user
launchctl bootstrap "gui/$(id -u)" ~/Library/LaunchAgents/com.gsmlg.proxy-server.plist

# Restart after editing config.toml
launchctl kickstart -k "gui/$(id -u)/com.gsmlg.proxy-server"

# Inspect the service and its default stdio logs
launchctl print "gui/$(id -u)/com.gsmlg.proxy-server"
tail -f ~/.local/state/proxy-server/proxy-server.{out,err}.log

# Stop and unload the service
launchctl bootout "gui/$(id -u)/com.gsmlg.proxy-server"
```

### Configure macOS System Proxy

- **PAC mode** (recommended): System Settings -> Network -> Proxies -> **Automatic Proxy Configuration**, set URL to `http://127.0.0.1:1080/`
- **Manual HTTP/HTTPS proxy.** With the relay enabled, set Web Proxy (HTTP) and Secure Web Proxy (HTTPS) to `127.0.0.1:3128`. Clients connect without authentication. The relay applies PAC routing unless you set `-r=false`.

## Release Artifacts

Pushes to `main` produce `v0.1.<run_number>` releases. A `v*` tag supplies its own version, and manual runs accept an optional version. [Release workflow](.github/workflows/release.yml)

- **Binaries.** Release archives cover macOS and Linux on amd64 and arm64, plus FreeBSD on amd64. Each includes the binary, README, license, and example TOML. Use the accompanying `checksums.txt` to verify a download. [GitHub Releases](https://github.com/gsmlg-ci/proxy-server/releases)
- **Containers.** The workflow publishes Linux amd64 and arm64 images to `docker.io/gsmlg/proxy-server` and `ghcr.io/gsmlg-dev/proxy-server` with the release version and `latest` tags.
