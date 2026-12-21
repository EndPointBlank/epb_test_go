#!/usr/bin/env bash
set -o errexit

cd "$(dirname "$0")"

# Local dev only: create the database if it doesn't exist. Tables are created
# and seeded on app startup (CREATE TABLE IF NOT EXISTS), so the database only
# has to exist.
if [ -z "$DATABASE_URL" ]; then
    PGPASSWORD="${PGPASSWORD:-postgres}" createdb \
        -h "${PGHOST:-localhost}" \
        -U "${PGUSER:-postgres}" \
        epb_test_go_development 2>/dev/null || true
fi

# The SDK comes from go.mod, which pins an exact version and go.sum, which pins
# its hash. Nothing here moves it: a deploy must be able to reproduce a
# known-good SDK. Breakage on the SDK's master is the `sdk-canary` job's
# business in .github/workflows/ci.yml, which is allowed to fail and does not
# decide what this build ships.
go mod download
go build -o bin/epb_test_go .
