Runtime flags:

  - `--config`: path to TOML config file (default: `$XDG_CONFIG_HOME/proxy-server/config.toml` or `~/.config/proxy-server/config.toml` if present); priority: defaults < TOML < env vars < CLI flags
  - `-h`: PAC server listen address (default `:1080`)
  - `-l`: local HTTP/HTTPS proxy listen address (default `:3128`, active when `-u` / `UPSTREAM_PROXY` / config `proxy.upstream` is set)
  - `-u`: upstream HTTPS/HTTP/H2/H3 proxy URL, e.g. `https://user:pass@host:443` or `h3://user:pass@host:443` (also via `UPSTREAM_PROXY` env var)
  - `-proto`: upstream proxy protocol (`auto`, `h1`, `h2`, `h3`; default `auto`, also via `UPSTREAM_PROTOCOL` / `proxy.protocol`)
  - `-k`: skip TLS certificate verification for upstream HTTPS proxy (also via `UPSTREAM_INSECURE` env var)
  - `-r`: route only PAC-matched domains through upstream proxy and send all other traffic direct (default `true`; also via `PROXY_PAC_ROUTING` / `proxy.pac_routing`)
  - `-s`: proxy string inserted wherever `__PROXY__` appears in the PAC (default `PROXY 127.0.0.1:3128`)
  - `-g`: path to gfwlist.txt (base64 or plain text); if missing and default path is used, embedded gfwlist is used
  - `-d`: path to extra domains file (`domains.txt`), checked before gfwlist (higher priority); auto-reloads on file change, cache invalidates automatically
  - `-n`: path to noproxy domains file (`noproxy.txt`), checked first — matched domains always go DIRECT; auto-reloads on file change
  - `-p`: prints all domains (noproxy + domains.txt + gfwlist) and exits
  - `-log`: global zap log output (`stdio` [debug/info -> stdout, warn/error -> stderr], `stderr`, `stdout`/`-`, `off`, file path, or comma-separated targets; default `stdio`; also via `LOG_OUTPUT` / `log.output`; file outputs auto-rotate via lumberjack)
  - `-log-format`: global log format (`console` [Squid-style] or `json`; default: `console` for stdio, `json` for files; also via `LOG_FORMAT` / `log.format`)
  - `-log-level`: global log level (`debug`, `info`, `warn`, `error`; default `info`; also via `LOG_LEVEL` / `log.level`)
  - `-proxy-log`: override proxy access log output (inherits global `-log` by default; also via `PROXY_LOG_OUTPUT` / `proxy.log.output`)
  - `-proxy-log-format`: override proxy access log format (`console` or `json`; inherits global `-log-format` by default; also via `PROXY_LOG_FORMAT` / `proxy.log.format`)
  - `-proxy-log-level`: override proxy access log level (inherits global `-log-level` by default; also via `PROXY_LOG_LEVEL` / `proxy.log.level`)
