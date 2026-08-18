#!/usr/bin/env bash
# Stage 1 검증: user namespace 와 uid/gid 매핑.
#
# 확인하는 것:
#   - 컨테이너 안에서는 root 이고 capability 를 갖는다
#   - 호스트에서 보면 uid 100000 이다
#   - 호스트와는 다른 user namespace 다
#   - 그럼에도 호스트 자원에 대한 권한은 없다
set -uo pipefail
cd "$(dirname "$0")/.."
export PATH=$PATH:/usr/local/go/bin

HOSTID=100000
fail=0
check() { if eval "$2" >/dev/null 2>&1; then echo "  ok    $1"; else echo "  FAIL  $1"; fail=1; fi; }

echo "Stage 1 검증"
go build -o gontainer ./cmd/gontainer || { echo "  FAIL  빌드"; exit 1; }

check "root 가 아니면 거부"        '! ./gontainer run --quiet -- true'
check "unshare 제약 재현 도구 동작"  './gontainer debug unshare-userns'

out=$(sudo ./gontainer run --quiet -- id -u 2>/dev/null)
check "컨테이너 안에서 uid 0"       "[ \"$out\" = 0 ]"

caps=$(sudo ./gontainer run --quiet -- sh -c 'grep CapEff /proc/self/status | cut -f2' 2>/dev/null)
check "컨테이너 안에서 capability 보유" "[ \"$caps\" != 0000000000000000 ]"

map=$(sudo ./gontainer run --quiet -- cat /proc/self/uid_map 2>/dev/null | tr -s ' ')
check "uid_map = 0 $HOSTID 65536"   "[ \"\$(echo $map)\" = \"0 $HOSTID 65536\" ]"

# 호스트 쪽 관찰: 컨테이너 프로세스의 실제 소유자
tmp=$(mktemp)
sudo ./gontainer run --quiet -- sh -c 'sleep 3' &
sleep 1
pid=$(pgrep -f '^sleep 3$' | head -1)
[ -n "$pid" ] && awk '/^Uid:/{print $2}' /proc/$pid/status > "$tmp" 2>/dev/null
wait 2>/dev/null
check "호스트에서는 uid $HOSTID"    "[ \"\$(cat $tmp)\" = $HOSTID ]"
rm -f "$tmp"

check "호스트 user namespace 와 다름" \
  '[ "$(readlink /proc/self/ns/user)" != "$(sudo ./gontainer run --quiet -- readlink /proc/self/ns/user)" ]'
check "호스트 /etc/shadow 읽기 거부"  '! sudo ./gontainer run --quiet -- head -c1 /etc/shadow'
check "호스트 /etc 쓰기 거부"         '! sudo ./gontainer run --quiet -- touch /etc/gontainer-probe'

[ $fail -eq 0 ] && echo "Stage 1 통과" || { echo "Stage 1 실패"; exit 1; }
