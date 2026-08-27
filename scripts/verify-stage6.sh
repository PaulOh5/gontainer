#!/usr/bin/env bash
# Stage 6 검증: veth + bridge 네트워킹.
#
# 확인하는 것:
#   - 컨테이너가 주소를 받고 외부와 통신한다
#   - 이름 해석이 된다
#   - 컨테이너마다 다른 주소를 받는다
#   - 종료 경로와 무관하게 veth/lease 가 정리된다
#   - 이미지가 오염되지 않는다
#
# pipefail 은 쓰지 않는다 (grep -q 가 앞단을 SIGPIPE 로 죽인다).
set -u
cd "$(dirname "$0")/.."
export PATH=$PATH:/usr/local/go/bin

R=/var/lib/gontainer/images/ubuntu-24.04/rootfs
G="sudo ./gontainer run --quiet --rootfs $R"
LEASES=/var/lib/gontainer/net/leases
fail=0
check() { if eval "$2" >/dev/null 2>&1; then echo "  ok    $1"; else echo "  FAIL  $1"; fail=1; fi; }
leases() { ls $LEASES 2>/dev/null | wc -l; }
veths()  { ip -br link | grep -cE '^(gv-|gvc-)'; }

echo "Stage 6 검증"
go build -o gontainer ./cmd/gontainer || { echo "  FAIL  빌드"; exit 1; }

# --- 기본 연결성 ---
check "eth0 에 10.123.0.x 가 붙는다"  \
  "$G --name v6ip -- /bin/sh -c 'ip -4 -br addr show eth0' | grep -q '10\.123\.0\.'"
check "기본 경로가 게이트웨이를 향함"  \
  "$G --name v6rt -- /bin/ip route | grep -q 'default via 10.123.0.1'"
check "lo 가 활성화됨"                 "$G --name v6lo -- /bin/ping -c1 -W2 127.0.0.1"
check "게이트웨이에 도달"              "$G --name v6gw -- /bin/ping -c1 -W2 10.123.0.1"
check "외부에 도달 (NAT)"              "$G --name v6ext -- /bin/ping -c1 -W3 8.8.8.8"
check "이름 해석 (DNS)"                "$G --name v6dns -- /usr/bin/getent hosts google.com"
check "resolv.conf 에 루프백이 없음"   \
  "! $G --name v6rc -- /bin/grep -q '127\.' /etc/resolv.conf"

# --- 브리지 / NAT ---
check "브리지가 존재하고 주소를 가짐"   "ip -4 addr show gontbr0 | grep -q 10.123.0.1/24"
check "NAT 규칙이 정확히 1개"          \
  "[ \"\$(sudo iptables -t nat -S POSTROUTING | grep -c 10.123.0.0/24)\" = 1 ]"
$G --name v6nat2 -- /bin/true >/dev/null 2>&1
check "재실행해도 NAT 규칙이 안 쌓임"   \
  "[ \"\$(sudo iptables -t nat -S POSTROUTING | grep -c 10.123.0.0/24)\" = 1 ]"

# --- 동시 실행 ---
for n in v6c1 v6c2 v6c3; do
  $G --name $n -- /bin/sh -c 'ip -4 -br addr show eth0 | awk "{print \$3}"' >/tmp/$n.ip 2>/dev/null &
done
wait
uniq_ips=$(cat /tmp/v6c1.ip /tmp/v6c2.ip /tmp/v6c3.ip 2>/dev/null | sort -u | wc -l)
check "동시 실행 3개가 서로 다른 주소"  "[ $uniq_ips -eq 3 ]"
rm -f /tmp/v6c*.ip

# --- 정리 ---
check "정상 종료 후 lease 0"           "[ \$($G --name v6ok -- /bin/true >/dev/null 2>&1; leases) -eq 0 ]"
$G --name v6ng -- /bin/sh -c 'exit 42' >/dev/null 2>&1
check "비정상 종료 후 lease 0"          "[ \$(leases) -eq 0 ]"
timeout 1 sudo ./gontainer run --quiet --init --stop-timeout 3s --rootfs "$R" --name v6sig -- /bin/sleep 30 >/dev/null 2>&1
check "시그널 종료 후 lease 0"          "[ \$(leases) -eq 0 ]"
check "잔여 veth 없음"                  "[ \$(veths) -eq 0 ]"

# --- 이미지 무결성 (Stage 3 의 공유 이미지 문제) ---
check "이미지의 .oldroot 이 남아있음"   "sudo test -d $R/.oldroot"
check "이미지의 resolv.conf 가 비어있음" "[ ! -s $R/etc/resolv.conf ]"

# --- --no-net ---
check "--no-net 은 eth0 이 없다"        \
  "! sudo ./gontainer run --quiet --no-net --rootfs $R --name v6non -- /bin/ip -br link show eth0"

[ $fail -eq 0 ] && echo "Stage 6 통과" || { echo "Stage 6 실패"; exit 1; }
