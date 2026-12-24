#!/usr/bin/env bash
set -euo pipefail

# Run this script through fleet-check-slot on a developer host. make test-pkg
# owns disposable PostgreSQL/Redis/NATS, migrations and cleanup; no existing DB
# or authority is used. Export content is immutable bytea in that PostgreSQL.
cd "$(dirname "${BASH_SOURCE[0]}")/.."
make test-pkg 'PKG=./internal/domain ./internal/repository/postgres ./internal/handler ./internal/config ./internal/middleware ./cmd/api -run TestSharedResult\|TestNamedResult\|TestResultObserverGrant\|TestResultFence\|TestTurnCommandRepo_TypedWaitKinds\|TestTaskWaitRepo_Resolve\|TestEveryRouteParamIsClassified\|TestWorkspaceScope\|TestRBACRouteAudit\|TestAgentReadOnly\|TestProjectReader -v'
