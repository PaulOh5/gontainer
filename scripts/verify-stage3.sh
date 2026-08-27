#!/usr/bin/env bash
# Stage 3 검증: idmapped mount.
#
# 확인하는 것:
#   - 컨테이너가 이미지 파일을 자기 uid 체계로 본다 (65534 가 아니다)
#   - 컨테이너가 이미지에 쓸 수 있다
#   - uid 다양성이 보존된다 (전부 0 이 되는 것이 아니다)
#   - 디스크의 실제 소유권은 바뀌지 않는다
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

echo "Stage 3 검증"
go build -o gontainer ./cmd/gontainer || { echo "  FAIL  빌드"; exit 1; }

# 디스크의 원래 소유권을 기록해둔다
disk_before=$(sudo stat -c '%u:%g' "$R/etc")

check "루트가 65534 가 아니다"        "[ \"\$($G /usr/bin/stat -c %u / 2>/dev/null)\" != 65534 ]"
check "루트가 uid 0 으로 보인다"      "[ \"\$($G /usr/bin/stat -c %u / 2>/dev/null)\" = 0 ]"
check "idmapped 마운트로 표시됨"      "$G /bin/grep -q idmapped /proc/self/mountinfo"
check "이미지에 디렉터리 생성 가능"    "$G /bin/mkdir -p /opt/gontainer-verify"
check "이미지에 파일 쓰기 가능"        "$G /bin/sh -c 'echo ok > /etc/gontainer-verify'"

# uid 다양성: 전부 0 이 되면 안 된다
nonroot=$($G /usr/bin/stat -c %u /var/spool/rsyslog 2>/dev/null)
check "uid 다양성 보존 (rsyslog=102)"  "[ \"$nonroot\" = 102 ]"

# 디스크에는 컨테이너 root 가 만든 파일이 uid 0 으로 남는다
check "컨테이너가 쓴 파일은 디스크에 uid 0"  \
  "[ \"\$(sudo stat -c %u $R/etc/gontainer-verify 2>/dev/null)\" = 0 ]"
check "기존 파일의 디스크 소유권 불변"       \
  "[ \"\$(sudo stat -c '%u:%g' $R/etc)\" = \"$disk_before\" ]"
check "잔여 holder 프로세스 없음"            "! ps -eo cmd | grep -q '[_]_idmap-holder'"

sudo rm -rf "$R/opt/gontainer-verify" "$R/etc/gontainer-verify"

[ $fail -eq 0 ] && echo "Stage 3 통과" || { echo "Stage 3 실패"; exit 1; }
