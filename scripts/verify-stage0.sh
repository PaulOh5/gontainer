#!/usr/bin/env bash
# Stage 0 검증: 재료가 다 갖춰졌는가.
set -euo pipefail
cd "$(dirname "$0")/.."
export PATH=$PATH:/usr/local/go/bin

IMAGE=/var/lib/gontainer/images/ubuntu-24.04/rootfs
fail=0
check() { if eval "$2" >/dev/null 2>&1; then echo "  ok    $1"; else echo "  FAIL  $1"; fail=1; fi; }

echo "Stage 0 검증"
check "go 1.22+ 설치됨"        '[ "$(go env GOVERSION | sed "s/go1\.\([0-9]*\).*/\1/")" -ge 22 ]'
check "빌드 성공"              'go build -o gontainer ./cmd/gontainer'
check "go vet 통과"            'go vet ./...'
check "gofmt 클린"             '[ -z "$(gofmt -l .)" ]'
check "version 동작"           './gontainer version'
check "잘못된 인자는 exit 1"    '! ./gontainer bogus'
check "rootfs 존재"            "sudo test -d $IMAGE"
check "/sbin/init 이 systemd"  "sudo readlink $IMAGE/sbin/init | grep -q systemd"
check "Ubuntu 24.04 rootfs"    "sudo grep -q '24.04' $IMAGE/etc/os-release"

[ $fail -eq 0 ] && echo "Stage 0 통과" || { echo "Stage 0 실패"; exit 1; }
