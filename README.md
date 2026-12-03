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

# Or place the config at $XDG_CONFIG_HOME/pac-server/config.toml (default: ~/.config/pac-server/config.toml)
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

[proxy]
listen = ":3128"
upstream = "https://upstream.example.com:443"
protocol = "auto" # auto (h2/h1 ALPN), h1, h2, or h3 (or use h2:// / h3:// in upstream)
username = "your-username"
password = "your-password"
insecure = false
pac_routing = true
```

Precedence order (lowest to highest): built-in defaults < TOML config < environment variables (`UPSTREAM_PROXY`, `UPSTREAM_PROTOCOL`, `UPSTREAM_INSECURE`, `PROXY_PAC_ROUTING`) < explicit CLI flags.

### CLI Flags

| Flag | Default | Description |
|------|---------|-------------|
| `--config` | `$XDG_CONFIG_HOME/pac-server/config.toml` (`~/.config/pac-server/config.toml`) | Path to TOML config file (skipped silently if default path does not exist) |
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

Create `~/.config/pac-server/config.toml` (with `chmod 600` to protect upstream credentials):

```bash
mkdir -p ~/.config/pac-server ~/.local/state/proxy-server
cp config.toml.example ~/.config/pac-server/config.toml
chmod 600 ~/.config/pac-server/config.toml
```

Edit `~/.config/pac-server/config.toml` with your upstream HTTPS proxy and credentials:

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

Optional custom domain rules can also be placed in `~/.config/pac-server/domains.txt` and `~/.config/pac-server/noproxy.txt` (auto-reloaded without restarting).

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
  <string>/Users/<USER>/.config/pac-server</string>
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
