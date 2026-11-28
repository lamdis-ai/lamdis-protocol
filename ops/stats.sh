#!/bin/sh
# Aggregate app counts from app.lamdis.ai (docs/funnel.md).
#   sh ops/stats.sh [-days 7] [-json]
set -eu
cd "$(dirname "$0")/../node"
exec go run ./cmd/lamdis-stats "$@"
