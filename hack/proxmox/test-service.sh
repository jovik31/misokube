#!/usr/bin/env bash
# Keep the original singular entry point for existing lab scripts.
set -euo pipefail

exec bash "$(dirname -- "$0")/test-services.sh" "$@"
