#!/usr/bin/env bash
# Stage 5 검증: uts/ipc/cgroup namespace + PID 1 의 의무.
#
# 확인하는 것:
#   - hostname 이 격리된다
#   - 컨테이너가 자기 cgroup 을 / 로 보고 하위 계층을 만들 수 있다
#   - --init 이 좀비를 수거한다
#   - --init 이 SIGTERM 을 처리한다 (SIGKILL 승격이 필요 없어진다)
#   - 종료 코드가 컨테이너 밖으로 온전히 전달된다
#
# pipefail 은 쓰지 않는다 (grep -q 가 앞단을 SIGPIPE 로 죽인다).
set -u
cd "$(dirname "$0")/.."
export PATH=$PATH:/usr/local/go/bin

R=/var/lib/gontainer/images/ubuntu-24.04/rootfs
CG=/sys/fs/cgroup/gontainer
G="sudo ./gontainer run --quiet --rootfs $R"
fail=0
check() { if eval "$2" >/dev/null 2>&1; then echo "  ok    $1"; else echo "  FAIL  $1"; fail=1; fi; }

echo "Stage 5 검증"
go build -o gontainer ./cmd/gontainer || { echo "  FAIL  빌드"; exit 1; }

# --- namespace ---
check "hostname 이 컨테이너 이름"      "[ \"\$($G --name v5host -- /bin/hostname 2>/dev/null)\" = v5host ]"
check "--hostname 이 우선"             "[ \"\$($G --name v5h2 --hostname custom -- /bin/hostname 2>/dev/null)\" = custom ]"
check "호스트 hostname 은 그대로"      "[ \"\$(hostname)\" != v5host ]"

for ns in uts ipc cgroup; do
  host_ns=$(readlink /proc/self/ns/$ns)
  check "$ns namespace 가 호스트와 다름" \
    "[ \"\$($G --name v5ns -- /bin/readlink /proc/self/ns/$ns 2>/dev/null)\" != \"$host_ns\" ]"
done

# --- cgroup namespace + 위임 ---
check "자기 cgroup 을 / 로 본다"       "[ \"\$($G --name v5cg -- /bin/cat /proc/self/cgroup 2>/dev/null)\" = '0::/' ]"
check "cgroup2 가 마운트됨"            "$G --name v5cg2 -- /bin/grep -q 'cgroup2 /sys/fs/cgroup' /proc/mounts"
check "자기 memory.max 를 읽는다"      \
  "[ \"\$($G --name v5cg3 --memory 256M -- /bin/cat /sys/fs/cgroup/memory.max 2>/dev/null)\" = 268435456 ]"
check "하위 cgroup 생성 가능 (위임)"    "$G --name v5cg4 -- /bin/mkdir /sys/fs/cgroup/svc"
check "제한 파일은 위임하지 않음"       \
  "! $G --name v5cg5 --memory 256M -- /bin/sh -c 'echo max > /sys/fs/cgroup/memory.max'"

$G --name v5tree -- /bin/mkdir -p /sys/fs/cgroup/a/b/c >/dev/null 2>&1
check "하위 계층이 있어도 재귀 정리됨"  "[ ! -d $CG/v5tree ]"

# --- PID 1 의 의무: 좀비 수거 ---
# 손자를 만들고 중간 부모를 즉시 죽여 PID 1 에 재부모화시킨다.
ORPHAN='/bin/sh -c "/bin/sleep 0.3 & exit"; exec /bin/sleep 1.5'
zombies() {
  sudo ./gontainer run --quiet $1 --rootfs "$R" --name "$2" -- /bin/sh -c "$ORPHAN" >/dev/null 2>&1 &
  sleep 1.0
  ps -eo uid,stat --no-headers 2>/dev/null | awk '$1==100000 && $2 ~ /^Z/' | wc -l
  wait 2>/dev/null
}
z_off=$(zombies "" v5zoff)
z_on=$(zombies "--init" v5zon)
check "--init 없으면 좀비가 남는다"     "[ $z_off -ge 1 ]"
check "--init 이 좀비를 수거한다"       "[ $z_on -eq 0 ]"

# --- PID 1 의 의무: 시그널 ---
# --init 없으면 PID 1 에 핸들러가 없어 SIGTERM 이 무시되고, 부모가 유예 후
# SIGKILL 로 승격한다. --init 이면 즉시 응답해야 한다.
elapsed() {
  local s=$SECONDS
  timeout 1 sudo ./gontainer run --quiet --stop-timeout 3s $1 --rootfs "$R" --name "$2" -- /bin/sleep 30 >/dev/null 2>&1
  echo $(( SECONDS - s ))
}
t_off=$(elapsed "" v5soff)
t_on=$(elapsed "--init" v5son)
check "--init 없으면 SIGKILL 승격 대기"  "[ $t_off -ge 3 ]"
check "--init 이 SIGTERM 에 즉시 응답"   "[ $t_on -le 2 ]"

# --- 종료 코드 전파 ---
sudo ./gontainer run --quiet --init --rootfs "$R" --name v5rc -- /bin/sh -c 'exit 42' >/dev/null 2>&1
check "--init 이 종료 코드를 전달 (42)" "[ $? -eq 42 ]"
sudo ./gontainer run --quiet --rootfs "$R" --name v5rc2 -- /bin/sh -c 'exit 42' >/dev/null 2>&1
check "exec 경로도 종료 코드 전달 (42)" "[ $? -eq 42 ]"

check "실행 후 잔여 cgroup 없음"        "[ -z \"\$(ls $CG 2>/dev/null | grep ^v5)\" ]"

[ $fail -eq 0 ] && echo "Stage 5 통과" || { echo "Stage 5 실패"; exit 1; }
