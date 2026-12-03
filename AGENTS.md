Runtime flags:

  - `--config`: path to TOML config file (default: `$XDG_CONFIG_HOME/pac-server/config.toml` or `~/.config/pac-server/config.toml` if present); priority: defaults < TOML < env vars < CLI flags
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
