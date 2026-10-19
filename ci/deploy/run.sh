#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../.."
bash -n deploy/stage.sh deploy/apply-host.sh deploy/rollback-host.sh
python3 -m unittest discover -s ci/deploy -v
cd deploy/minio-account
go test -race ./...
go vet ./...
go build -o /dev/null .
go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 ./...
