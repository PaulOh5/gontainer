#!/usr/bin/env bash
# Stage 8 검증: 생명주기 (LXC 모델).
#
# 확인하는 것:
#   - run <name> 이 백그라운드로 부팅하고 즉시 반환한다
#   - 컨테이너가 gontainer 프로세스보다 오래 산다
#   - list / exec / logs / stop / delete 가 동작한다
#   - 죽은 컨테이너를 pid 재사용과 구분한다
#   - 정지 후에도 목록에 남고, delete 로만 사라진다
#
# pipefail 은 쓰지 않는다 (grep -q 가 앞단을 SIGPIPE 로 죽인다).
set -u
cd "$(dirname "$0")/.."
export PATH=$PATH:/usr/local/go/bin

G="sudo ./gontainer"
N=v8box
CG=/sys/fs/cgroup/gontainer
fail=0
check() { if eval "$2" >/dev/null 2>&1; then echo "  ok    $1"; else echo "  FAIL  $1"; fail=1; fi; }

echo "Stage 8 검증"
go build -o gontainer ./cmd/gontainer || { echo "  FAIL  빌드"; exit 1; }
$G delete --force $N >/dev/null 2>&1 || true

# --- 백그라운드 부팅 ---
start=$(date +%s%N)
out=$($G run $N 2>&1)
elapsed=$(( ($(date +%s%N) - start) / 1000000 ))
check "run <name> 이 성공"                "echo '$out' | grep -q '시작됨'"
check "즉시 반환한다 (<15초)"              "[ $elapsed -lt 15000 ]"
check "IP 를 보고한다"                     "echo '$out' | grep -q '10\.123\.0\.'"

# 자원 정리 검사는 이 컨테이너 몫만 본다. 다른 컨테이너가 떠 있으면 전역
# 검사(veth 가 하나도 없다)는 그 컨테이너 때문에 실패한다.
octet=$(echo "$out" | grep -oE '10\.123\.0\.[0-9]+' | head -1 | cut -d. -f4)

# --- 컨테이너가 gontainer 보다 오래 산다 ---
check "run 프로세스가 남아있지 않음"        "! pgrep -f '^\./gontainer run $N\$'"
check "관리 프로세스가 살아있음"            "pgrep -f '__supervise $N'"
check "컨테이너 PID 1 이 systemd"           "[ \"\$($G exec $N --no-tty -- ps -p 1 -o comm=)\" = systemd ]"

# --- list ---
check "list 에 RUNNING 으로 나옴"          "$G list | grep -q '$N.*RUNNING'"
check "list 에 IP 가 나옴"                 "$G list | grep -q '$N.*10\.123\.0\.'"

# 부팅이 끝날 때까지 기다린다
for _ in $(seq 1 30); do
  [ "$($G exec $N --no-tty -- systemctl is-system-running 2>/dev/null)" = running ] && break
  sleep 1
done

# --- exec ---
check "systemd 가 부팅을 마침"             "[ \"\$($G exec $N --no-tty -- systemctl is-system-running)\" = running ]"
check "hostname 이 컨테이너 이름"           "[ \"\$($G exec $N --no-tty -- hostname)\" = $N ]"
check "exec 안에서 네트워크 동작"           "$G exec $N --no-tty -- ping -c1 -W3 8.8.8.8"
check "exec 안에서 DNS 동작"                "$G exec $N --no-tty -- getent hosts google.com"
check "exec 이 종료 코드를 전달"            "! $G exec $N --no-tty -- sh -c 'exit 7'"
check "exec 이 컨테이너 pid namespace 안"   "[ \"\$($G exec $N --no-tty -- sh -c 'ls /proc | grep -c \"^[0-9]\"')\" -lt 100 ]"

# --- logs ---
check "logs 에 부팅 메시지가 있음"          "$G logs $N | grep -q 'systemd'"

# --- 상태 판별 ---
check "실행 중이 아닌 이름은 exec 거부"     "! $G exec nosuch --no-tty -- true"
check "state.json 에 pid_ns_inode 기록"     "sudo grep -q pid_ns_inode /var/lib/gontainer/$N/state.json"

# --- stop ---
start=$(date +%s%N)
$G stop $N >/dev/null 2>&1
stop_ms=$(( ($(date +%s%N) - start) / 1000000 ))
echo "        (stop 소요: ${stop_ms}ms)"
check "stop 이 SIGKILL 승격 없이 끝남"      "[ $stop_ms -lt 9000 ]"
check "정지 후 STOPPED 로 표시"             "$G list | grep -q '$N.*STOPPED'"
check "정지 후에도 목록에 남음"             "$G list | grep -q '$N'"
check "정지된 컨테이너에 exec 거부"         "! $G exec $N --no-tty -- true"
check "정지 후 cgroup 정리됨"               "[ ! -d $CG/$N ]"
check "정지 후 veth 정리됨"                 "! ip -br link | grep -qE '^gvc?-$octet@'"
check "정지 후 lease 정리됨"                "[ ! -e /var/lib/gontainer/net/leases/$octet ]"

# --- delete ---
check "실행 중이 아니면 delete 성공"        "$G delete $N"
check "delete 후 목록에서 사라짐"           "! $G list | grep -q '$N'"
check "delete 후 상태 디렉터리 없음"        "[ ! -d /var/lib/gontainer/$N ]"

# --- 중복 실행 방지 ---
$G run $N >/dev/null 2>&1
check "이미 실행 중이면 run 거부"           "! $G run $N"
$G delete --force $N >/dev/null 2>&1
check "--force delete 가 실행 중인 것도 정리" "[ ! -d /var/lib/gontainer/$N ]"

[ $fail -eq 0 ] && echo "Stage 8 통과" || { echo "Stage 8 실패"; exit 1; }
