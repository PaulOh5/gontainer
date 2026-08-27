#!/usr/bin/env bash
# Stage 2 검증: mount namespace 와 pivot_root.
#
# 확인하는 것:
#   - 컨테이너가 이미지의 루트를 본다
#   - 호스트 파일시스템이 보이지 않는다
#   - /proc, /sys 가 컨테이너 자신의 것이다
#   - 호스트 마운트 트리가 오염되지 않는다
set -uo pipefail
cd "$(dirname "$0")/.."
export PATH=$PATH:/usr/local/go/bin

R=/var/lib/gontainer/images/ubuntu-24.04/rootfs
# Stage 9 에서 overlay 가 기본이 되었다. 이 스크립트가 확인하는 것은 이미지에
# 직접 마운트하는 경로이므로 --no-overlay 로 고정한다. overlay 쪽은
# verify-stage9.sh 가 본다.
G="sudo ./gontainer run --quiet --no-overlay --rootfs $R --"
fail=0
check() { if eval "$2" >/dev/null 2>&1; then echo "  ok    $1"; else echo "  FAIL  $1"; fail=1; fi; }

echo "Stage 2 검증"
go build -o gontainer ./cmd/gontainer || { echo "  FAIL  빌드"; exit 1; }

before=$(findmnt -n | wc -l)

check "이미지의 /etc/os-release 를 본다"  "$G /bin/grep -q 'Ubuntu 24.04' /etc/os-release"
check "호스트 /home/baro 가 보이지 않음"   "! $G /bin/test -d /home/baro"
check "루트가 ext4 마운트 포인트"          "$G /bin/grep -qE '^[^ ]+ / ext4' /proc/mounts"
check "/proc 이 마운트됨"                  "$G /bin/grep -q ' /proc proc ' /proc/mounts"
check "/sys 가 마운트됨"                   "$G /bin/grep -q ' /sys sysfs ' /proc/mounts"
check "/.oldroot 이 마운트가 아님"         "! $G /bin/grep -q ' /.oldroot ' /proc/mounts"
check "새 pid namespace 의 PID 1"          "[ \"\$($G /bin/sh -c 'echo \$\$' 2>/dev/null)\" = 1 ]"
check "이미지의 device 노드가 동작"        "$G /bin/sh -c 'echo x > /dev/null && head -c1 /dev/zero >/dev/null'"
check "userns 안에서 mknod 는 거부됨"      "! $G /bin/mknod /dev/probe c 1 3"
check "chroot 탈출 시연이 동작"            "sudo ./gontainer debug chroot-escape"

after=$(findmnt -n | wc -l)
check "호스트 마운트 트리 무오염"          "[ $before -eq $after ]"

[ $fail -eq 0 ] && echo "Stage 2 통과" || { echo "Stage 2 실패"; exit 1; }
