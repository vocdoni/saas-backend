#!/usr/bin/env bash
# sequencer-private: gives the rest of the CI job read access to the private vocdoni-sequencer
# module over ssh, with the read-only deploy key in $DEPLOY_KEY. Delete once the module is public.
set -euo pipefail

: "${DEPLOY_KEY:?VOCDONI_SEQUENCER_DEPLOY_KEY secret not available (fork PRs get no secrets)}"
key="$RUNNER_TEMP/vocdoni-sequencer-key"
hosts="$RUNNER_TEMP/github-known-hosts"

install -m 600 /dev/null "$key"
printf '%s\n' "$DEPLOY_KEY" > "$key"
echo 'github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl' > "$hosts"

# Job-scoped through $GITHUB_ENV rather than git config --global.
{
  echo "GIT_CONFIG_COUNT=1"
  echo "GIT_CONFIG_KEY_0=url.ssh://git@github.com/vocdoni/vocdoni-sequencer.insteadOf"
  echo "GIT_CONFIG_VALUE_0=https://github.com/vocdoni/vocdoni-sequencer"
  echo "GIT_SSH_COMMAND=ssh -i $key -o IdentitiesOnly=yes -o UserKnownHostsFile=$hosts -o StrictHostKeyChecking=yes"
} >> "$GITHUB_ENV"
