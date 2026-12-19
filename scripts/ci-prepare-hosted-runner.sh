#!/usr/bin/env bash
# Only heavy builds and real resident smoke need space on a disposable hosted VM.
set -euo pipefail
[[ "$RUNNER_ENVIRONMENT" == github-hosted ]]
[[ "$1" == disk || "$1" == resident ]]
df -h /
sudo rm -rf /usr/share/dotnet /usr/local/lib/android /opt/ghc /usr/local/.ghcup /usr/share/swift /opt/hostedtoolcache/CodeQL
df -h /
# Ubuntu's AppArmor restriction prevents bwrap uid_map inside the smoke containers.
if [[ "$1" == resident && -f /proc/sys/kernel/apparmor_restrict_unprivileged_userns ]]; then
  sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0
fi
