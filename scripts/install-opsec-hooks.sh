#!/usr/bin/env sh
# Enable the repository-bundled pre-push OpSec hook for this clone/worktree.
set -eu

REPO_ROOT="$(git rev-parse --show-toplevel)"
git -C "$REPO_ROOT" config core.hooksPath .githooks
chmod +x "$REPO_ROOT/.githooks/pre-push"
python3 "$REPO_ROOT/scripts/public-opsec-check.py" --mode self-test
echo "Enabled core.hooksPath=.githooks for $REPO_ROOT"
