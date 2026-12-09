default: build

download:
	curl -fsSL https://raw.githubusercontent.com/gfwlist/gfwlist/refs/heads/master/gfwlist.txt -o gfwlist.txt

update-gfwlist: download

build:
	@CGO_ENABLED=0 go build -o proxy-server .

install:
	@mkdir -p $(HOME)/.local/bin
	@CGO_ENABLED=0 go build -o $(HOME)/.local/bin/proxy-server.tmp .
	@mv -f $(HOME)/.local/bin/proxy-server.tmp $(HOME)/.local/bin/proxy-server

install-launchd: install
	@mkdir -p $(HOME)/.config/proxy-server $(HOME)/.local/state/proxy-server $(HOME)/Library/LaunchAgents
	@if [ ! -f $(HOME)/.config/proxy-server/config.toml ]; then cp config.toml.example $(HOME)/.config/proxy-server/config.toml && chmod 600 $(HOME)/.config/proxy-server/config.toml; fi
	@sed 's|__HOME__|$(HOME)|g' com.gsmlg.proxy-server.plist.example > $(HOME)/Library/LaunchAgents/com.gsmlg.proxy-server.plist
	@plutil -lint $(HOME)/Library/LaunchAgents/com.gsmlg.proxy-server.plist
