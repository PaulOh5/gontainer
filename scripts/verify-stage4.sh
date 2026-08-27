#!/usr/bin/env bash
# Stage 4 검증: cgroup v2 자원 제한.
#
# 확인하는 것:
#   - 제한이 cgroup 파일에 실제로 반영된다
#   - 메모리 상한 초과 시 커널이 OOM kill 한다
#   - pids 상한이 fork 를 막는다
#   - no-internal-process 규칙을 지킨다
#   - 종료 후 cgroup 이 정리된다
# pipefail 은 쓰지 않는다. grep -q 는 매칭을 찾는 즉시 종료하는데, 그러면 앞단
# 명령이 SIGPIPE 로 죽어 파이프라인 전체가 실패로 판정된다. 아래에서는 출력을
# 변수에 담아 문자열로 검사한다.
set -u
cd "$(dirname "$0")/.."
export PATH=$PATH:/usr/local/go/bin

R=/var/lib/gontainer/images/ubuntu-24.04/rootfs
CG=/sys/fs/cgroup/gontainer
fail=0
check() { if eval "$2" >/dev/null 2>&1; then echo "  ok    $1"; else echo "  FAIL  $1"; fail=1; fi; }

echo "Stage 4 검증"
go build -o gontainer ./cmd/gontainer || { echo "  FAIL  빌드"; exit 1; }

check "제한값 파서 단위 테스트"      'go test ./internal/cgroup'
check "잘못된 memory 값 거부"        "! sudo ./gontainer run --quiet --rootfs $R --name v4bad --memory 0 -- /bin/true"
check "잘못된 cpu 값 거부"           "! sudo ./gontainer run --quiet --rootfs $R --name v4bad --cpu 0% -- /bin/true"

# 살아 있는 컨테이너의 cgroup 파일을 호스트에서 관찰한다
sudo ./gontainer run --quiet --rootfs "$R" --name v4live --memory 128M --pids 50 --cpu 25% -- /bin/sleep 2 &
sleep 0.8
check "memory.max 반영 (128MiB)"     "[ \"\$(cat $CG/v4live/memory.max 2>/dev/null)\" = 134217728 ]"
check "memory.swap.max 차단"         "[ \"\$(cat $CG/v4live/memory.swap.max 2>/dev/null)\" = 0 ]"
check "pids.max 반영"                "[ \"\$(cat $CG/v4live/pids.max 2>/dev/null)\" = 50 ]"
check "cpu.max 반영 (25%)"           "[ \"\$(cat $CG/v4live/cpu.max 2>/dev/null)\" = '25000 100000' ]"
check "프로세스가 리프에 들어있음"    "[ \"\$(wc -l < $CG/v4live/cgroup.procs 2>/dev/null)\" -ge 1 ]"
wait

check "종료 후 리프 cgroup 정리됨"    "[ ! -d $CG/v4live ]"
check "부모에 컨트롤러 위임됨"        "grep -q memory $CG/cgroup.subtree_control"
check "no-internal-process 준수"      "[ \"\$(wc -l < $CG/cgroup.procs)\" = 0 ]"

# OOM kill: tail /dev/zero 는 읽은 것을 전부 버퍼에 쌓는다
timeout 30 sudo ./gontainer run --quiet --rootfs "$R" --name v4oom --memory 32M -- /usr/bin/tail /dev/zero
oom_rc=$?
check "메모리 초과 시 SIGKILL (137)"  "[ $oom_rc -eq 137 ]"

# pids 상한
pids_out=$(timeout 20 sudo ./gontainer run --quiet --rootfs "$R" --name v4pids --pids 20 -- \
      /bin/sh -c 'n=0; while [ $n -lt 60 ]; do sleep 20 & n=$((n+1)); done' 2>&1)
shopt -s nocasematch
check "pids 상한이 fork 를 막음"      '[[ "$pids_out" == *"cannot fork"* ]]'
shopt -u nocasematch

clone_out=$(sudo strace -f -qq -e trace=clone3 ./gontainer run --quiet --rootfs "$R" \
            --name v4clone -- /bin/true 2>&1)
check "CLONE_INTO_CGROUP 사용"        '[[ "$clone_out" == *CLONE_INTO_CGROUP* ]]'
check "cgroup fd 가 clone3 에 전달됨"  '[[ "$clone_out" == *"cgroup="* ]]' 

# 부모가 시그널로 죽어도 cgroup 이 새지 않아야 한다.
#
# 컨테이너 PID 1 은 아직 시그널 핸들러가 없어서 SIGTERM 을 무시한다 (커널이
# namespace init 에 SIGNAL_UNKILLABLE 을 건다). 부모가 유예 후 SIGKILL 로
# 승격하므로 3초 남짓이면 끝나야 한다. Stage 5 에서 PID 1 이 시그널을 다루게
# 되면 이 항목은 승격 없이 통과해야 한다.
sig_start=$SECONDS
timeout 1 sudo ./gontainer run --quiet --stop-timeout 3s --rootfs "$R" --name v4sig -- /bin/sleep 60 >/dev/null 2>&1
sig_elapsed=$(( SECONDS - sig_start ))
check "SIGTERM 후에도 cgroup 정리됨"  "[ ! -d $CG/v4sig ]"
check "SIGTERM 이 무한 대기하지 않음"  "[ $sig_elapsed -le 8 ]"

check "실행 후 잔여 cgroup 없음"      "[ -z \"\$(ls $CG 2>/dev/null | grep ^v4)\" ]"

[ $fail -eq 0 ] && echo "Stage 4 통과" || { echo "Stage 4 실패"; exit 1; }
