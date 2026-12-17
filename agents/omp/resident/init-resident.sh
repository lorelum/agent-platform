#!/bin/sh
set -eu
: "${XDG_DATA_HOME:?XDG_DATA_HOME must be set}"
test -f /opt/agents/omp/bin/omp
test -x /opt/agents/omp/bin/omp
# Config is projected before native startup, never copied onto the state PVC.
test -f /etc/omp-config/config.yml
test -f /etc/omp-config/models.yml
mkdir -p "$HOME/.omp/agent" /var/lib/omp-state/db /var/lib/omp-state/plugins "$XDG_DATA_HOME/omp"
link_native() {
    source=$1
    destination=$2
    if [ -L "$destination" ] && [ "$(readlink "$destination")" = "$source" ]; then
        return
    fi
    if [ -e "$destination" ] || [ -L "$destination" ]; then
        echo "OMP native path conflicts with managed input: $destination" >&2
        exit 1
    fi
    ln -s "$source" "$destination"
}
link_native /etc/omp-config/config.yml "$HOME/.omp/agent/config.yml"
link_native /etc/omp-config/models.yml "$HOME/.omp/agent/models.yml"
# XDG also relocates databases and session assets, not just plugins.
# Persist only the required data; caches and other native data stay ephemeral.
if [ ! -e /var/lib/omp-state/marketplaces.json ]; then
    printf '{"version":1,"marketplaces":[]}\n' > /var/lib/omp-state/marketplaces.json
fi
link_native /var/lib/omp-state/plugins "$XDG_DATA_HOME/omp/plugins"
cp /var/lib/omp-state/marketplaces.json "$XDG_DATA_HOME/omp/marketplaces.json"
link_native /var/lib/omp-state/plugins "$HOME/.omp/plugins"
# SQLite resolves the DB symlink; WAL/SHM must remain beside the actual DB.
for database in agent history stats; do
    touch "/var/lib/omp-state/db/$database.db"
    if [ "$database" = stats ]; then
        link_native "/var/lib/omp-state/db/$database.db" "$HOME/.omp/stats.db"
    else
        link_native "/var/lib/omp-state/db/$database.db" "$HOME/.omp/agent/$database.db"
    fi
    link_native "/var/lib/omp-state/db/$database.db" "$XDG_DATA_HOME/omp/$database.db"
done
for directory in sessions blobs memories custom-session-files; do
    mkdir -p "/var/lib/omp-state/$directory"
    link_native "/var/lib/omp-state/$directory" "$HOME/.omp/agent/$directory"
    link_native "/var/lib/omp-state/$directory" "$XDG_DATA_HOME/omp/$directory"
done
# Persist only the native user instruction, not the whole agent directory.
mkdir -p /var/lib/omp-state/instructions
link_native /var/lib/omp-state/instructions/AGENTS.md "$HOME/.omp/agent/AGENTS.md"
