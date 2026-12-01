#!/usr/bin/env bash
# 리눅스용·윈도우용 ragpipe 실행 파일을 빌드한다. 의존성은 vendor/ 에 들어 있어 인터넷이 필요 없다.
#   GO=/경로/go scripts/build.sh    (GO 를 안 주면 PATH 의 go)
set -euo pipefail
cd "$(dirname "$0")/.."
GO=${GO:-go}
export GOFLAGS=-mod=vendor CGO_ENABLED=0 GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off
mkdir -p out/linux out/windows
"$GO" vet ./cmd/... ./internal/... ./db
"$GO" test ./internal/...
"$GO" build -trimpath -ldflags="-s -w" -o out/linux/ragpipe ./cmd/ragpipe
GOOS=windows GOARCH=amd64 "$GO" vet ./cmd/... ./internal/... ./db
GOOS=windows GOARCH=amd64 "$GO" build -trimpath -ldflags="-s -w" -o out/windows/ragpipe.exe ./cmd/ragpipe
ls -la out/linux/ragpipe out/windows/ragpipe.exe
