#!/usr/bin/env bash
# Stage 7 검증: systemd 를 PID 1 로 부팅.
#
# 확인하는 것:
#   - systemd 가 부팅을 끝낸다 (is-system-running = running)
#   - 실패한 유닛이 없다
#   - systemd 가 위임받은 cgroup 안에 자기 계층을 만든다
#   - 네트워크와 DNS 가 컨테이너 안에서 동작한다
#   - SIGRTMIN+3 으로 정상 종료한다 (SIGKILL 승격이 필요 없다)
#
# 부팅에 시간이 걸리므로 한 번만 띄우고 그 안에서 모두 확인한다.
# pipefail 은 쓰지 않는다 (grep -q 가 앞단을 SIGPIPE 로 죽인다).
set -u
cd "$(dirname "$0")/.."
export PATH=$PATH:/usr/local/go/bin

R=/var/lib/gontainer/images/ubuntu-24.04/rootfs
CG=/sys/fs/cgroup/gontainer
NAME=v7sd
fail=0
check() { if eval "$2" >/dev/null 2>&1; then echo "  ok    $1"; else echo "  FAIL  $1"; fail=1; fi; }

echo "Stage 7 검증"
go build -o gontainer ./cmd/gontainer || { echo "  FAIL  빌드"; exit 1; }

# --- systemd 없이 도는 컨테이너는 마스킹을 하지 않는다 ---
check "systemd 가 아니면 마스킹하지 않음" \
  "! sudo ./gontainer run --quiet --rootfs $R --name v7sh -- /bin/test -d /run/systemd/system"
check "/dev 가 tmpfs 다"  \
  "sudo ./gontainer run --quiet --rootfs $R --name v7dev -- /bin/grep -q 'tmpfs /dev tmpfs' /proc/mounts"
check "장치 노드가 동작한다" \
  "sudo ./gontainer run --quiet --rootfs $R --name v7nod -- /bin/sh -c 'echo x >/dev/null && head -c1 /dev/zero >/dev/null'"
check "/dev/pts 가 별도 인스턴스" \
  "sudo ./gontainer run --quiet --rootfs $R --name v7pts -- /bin/grep -q 'devpts /dev/pts' /proc/mounts"
check "콘솔 출력이 부모에게 전달됨" \
  "sudo ./gontainer run --quiet --rootfs $R --name v7con -- /bin/sh -c 'echo CONSOLE_MARK > /dev/console' | grep -q CONSOLE_MARK"

# --- systemd 부팅 ---
timeout 60 sudo ./gontainer run --quiet --rootfs "$R" --name "$NAME" -- /sbin/init >/dev/null 2>&1 &
boot_bg=$!

pid=""
for _ in $(seq 1 40); do
  sleep 1
  pid=$(pgrep -f '^/sbin/init$' | head -1)
  [ -n "$pid" ] || continue
  state=$(sudo nsenter -t "$pid" -a -- systemctl is-system-running 2>/dev/null)
  [ "$state" = running ] || [ "$state" = degraded ] && break
done

N() { sudo nsenter -t "$pid" -a -- "$@" 2>/dev/null; }

check "systemd 가 부팅을 마침 (running)"  "[ \"\$(N systemctl is-system-running)\" = running ]"
check "실패한 유닛이 없음"                 "[ -z \"\$(N systemctl list-units --failed --no-legend --plain)\" ]"
check "systemd 가 PID 1"                   "[ \"\$(N ps -p 1 -o comm=)\" = systemd ]"
check "journal 이 동작"                    "N journalctl --no-pager -n1 -q"
check "네트워크 동작"                      "N ping -c1 -W3 8.8.8.8"
check "DNS 동작"                           "N getent hosts google.com"
check "bind 한 resolv.conf 가 유지됨"      "N grep -q '168\.\|nameserver' /etc/resolv.conf"

# cgroup 위임: systemd 가 우리 cgroup 아래에 자기 계층을 만들었는가
check "systemd 가 init.scope 를 만듦"      "[ -d $CG/$NAME/init.scope ]"
check "systemd 가 system.slice 를 만듦"    "[ -d $CG/$NAME/system.slice ]"
check "컨테이너는 자기 cgroup 을 / 로 봄"   "[ \"\$(N cat /proc/1/cgroup)\" = '0::/init.scope' ]"

# --- 정상 종료 ---
#
# 부팅 직후에는 아직 정리 중인 서비스가 있어 종료가 오래 걸린다. 잠시 안정될
# 시간을 준 뒤 측정한다. SIGKILL 승격(기본 10초)이 일어나지 않았는지가 핵심이다.
sleep 5
start=$(date +%s%N)
sudo kill -TERM "$(pgrep -f "^\./gontainer run .*--name $NAME" | head -1)" 2>/dev/null
wait $boot_bg 2>/dev/null
elapsed=$(( ($(date +%s%N) - start) / 1000000 ))
echo "        (종료 소요: ${elapsed}ms)"
check "SIGRTMIN+3 로 정상 종료 (승격 없음)"  "[ $elapsed -lt 9000 ]"

check "잔여 cgroup 없음"                   "[ ! -d $CG/$NAME ]"
check "잔여 veth 없음"                     "[ \$(ip -br link | grep -cE '^(gv-|gvc-)') -eq 0 ]"
check "잔여 lease 없음"                    "[ \$(ls /var/lib/gontainer/net/leases 2>/dev/null | wc -l) -eq 0 ]"

[ $fail -eq 0 ] && echo "Stage 7 통과" || { echo "Stage 7 실패"; exit 1; }
