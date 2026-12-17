#!/bin/sh
set -eu
test -f /opt/agents/codex/node_modules/.bin/codex
test -x /opt/agents/codex/node_modules/.bin/codex
# Templates are optional inputs; unselected agents do not need configuration.
if [ -f /etc/codex-config/config.toml ]; then
    mkdir -p "$HOME/.codex"
    config="$HOME/.codex/config.toml"
    # Only the old platform-managed link is migrated, never user links.
    if [ -L "$config" ] && [ "$(readlink "$config")" = /etc/codex-config/config.toml ]; then
        rm "$config"
    fi
    if [ ! -e "$config" ] && [ ! -L "$config" ]; then
        cp /etc/codex-config/config.toml "$config"
    fi
fi
