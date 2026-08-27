#!/usr/bin/env bash
# Stage 9 검증: overlayfs 로 이미지 공유.
#
# 확인하는 것:
#   - 이미지는 읽기 전용 lower 가 되고 컨테이너의 쓰기는 upper 로만 간다
#   - 컨테이너 여러 개가 같은 이미지를 쓰면서 서로를 침범하지 않는다
#   - copy-up 과 whiteout 이 컨테이너 uid 체계로 기록된다
#   - upper 는 stop 후에도 남고 delete 가 지운다
#   - --no-overlay 는 예전대로 이미지에 직접 쓴다
#
# pipefail 은 쓰지 않는다 (grep -q 가 앞단을 SIGPIPE 로 죽인다).
set -u
cd "$(dirname "$0")/.."
export PATH=$PATH:/usr/local/go/bin

G="sudo ./gontainer"
R=/var/lib/gontainer/images/ubuntu-24.04/rootfs
A=v9a
B=v9b
fail=0
check() { if eval "$2" >/dev/null 2>&1; then echo "  ok    $1"; else echo "  FAIL  $1"; fail=1; fi; }

echo "Stage 9 검증"
go build -o gontainer ./cmd/gontainer || { echo "  FAIL  빌드"; exit 1; }
for n in $A $B; do $G delete --force $n >/dev/null 2>&1; done

# 이미지의 지문. 끝날 때 그대로여야 한다.
img_files=$(sudo find $R -xdev | wc -l)
img_etc=$(sudo stat -c '%u:%g:%Y' $R/etc)

# --- 레이어 구조 ---
$G run $A >/dev/null 2>&1
check "overlay 로 마운트됨"          "findmnt -no FSTYPE /var/lib/gontainer/$A/merged | grep -qx overlay"
check "lower 가 idmapped"            "grep -q ' /var/lib/gontainer/$A/lower .*idmapped' /proc/self/mountinfo"
check "컨테이너 루트가 overlay"      "[ \"\$($G exec $A --no-tty -- findmnt -no FSTYPE /)\" = overlay ]"
check "루트가 uid 0 으로 보인다"     "[ \"\$($G exec $A --no-tty -- stat -c %u /)\" = 0 ]"
check "컨테이너 루트에 쓰기 가능"    "$G exec $A --no-tty -- touch /root-writable"

# --- copy-up 과 whiteout ---
$G exec $A --no-tty -- sh -c 'echo hi > /etc/only-a; echo x >> /etc/hostname.orig 2>/dev/null; rm -f /etc/fstab' >/dev/null 2>&1
check "새 파일이 upper 에 생김"      "sudo test -f /var/lib/gontainer/$A/upper/etc/only-a"
check "upper 파일이 uid 100000"      "[ \"\$(sudo stat -c %u /var/lib/gontainer/$A/upper/etc/only-a)\" = 100000 ]"
check "삭제가 whiteout 으로 기록됨"  "[ \"\$(sudo stat -c %F /var/lib/gontainer/$A/upper/etc/fstab)\" = '문자 특수 파일' ] || \
                                      [ \"\$(sudo stat -c %F /var/lib/gontainer/$A/upper/etc/fstab)\" = 'character special file' ]"
check "컨테이너에서 fstab 이 사라짐" "! $G exec $A --no-tty -- test -e /etc/fstab"

# --- 이미지 불변 ---
check "이미지에 새 파일이 없음"      "! sudo test -e $R/etc/only-a"
check "이미지의 fstab 이 살아있음"   "sudo test -f $R/etc/fstab"
check "이미지 파일 수 불변"          "[ \$(sudo find $R -xdev | wc -l) -eq $img_files ]"
check "이미지 /etc 속성 불변"        "[ \"\$(sudo stat -c '%u:%g:%Y' $R/etc)\" = '$img_etc' ]"

# --- 컨테이너 간 격리 ---
$G run $B >/dev/null 2>&1
check "두 번째 컨테이너가 뜸"        "$G list | grep -q '$B.*RUNNING'"
check "B 는 A 의 파일을 못 본다"     "! $G exec $B --no-tty -- test -e /etc/only-a"
check "B 에는 fstab 이 그대로"       "$G exec $B --no-tty -- test -f /etc/fstab"
$G exec $B --no-tty -- sh -c 'echo hi > /etc/only-b' >/dev/null 2>&1
check "A 는 B 의 파일을 못 본다"     "! $G exec $A --no-tty -- test -e /etc/only-b"

# --- systemd 가 overlay 위에서 부팅한다 ---
for _ in $(seq 1 30); do
  [ "$($G exec $A --no-tty -- systemctl is-system-running 2>/dev/null)" = running ] && break
  sleep 1
done
check "systemd 가 부팅을 마침"       "[ \"\$($G exec $A --no-tty -- systemctl is-system-running)\" = running ]"

# --- stop 후에도 upper 는 남는다 ---
$G stop $A >/dev/null 2>&1
check "정지 후 merged 언마운트됨"    "! findmnt -no TARGET /var/lib/gontainer/$A/merged"
check "정지 후 lower 언마운트됨"     "! findmnt -no TARGET /var/lib/gontainer/$A/lower"
check "정지 후에도 upper 유지"       "sudo test -f /var/lib/gontainer/$A/upper/etc/only-a"

$G run $A >/dev/null 2>&1
check "재시작 후 파일이 남아있음"    "[ \"\$($G exec $A --no-tty -- cat /etc/only-a)\" = hi ]"
check "재시작 후 삭제도 유지됨"      "! $G exec $A --no-tty -- test -e /etc/fstab"

# --- delete 는 쓰기 레이어까지 지운다 ---
$G stop $A >/dev/null 2>&1
$G delete $A >/dev/null 2>&1
check "delete 후 upper 없음"         "[ ! -d /var/lib/gontainer/$A ]"
check "delete 가 B 를 건드리지 않음" "$G list | grep -q '$B.*RUNNING'"

# --- --no-overlay 대조 ---
sudo rm -f $R/etc/direct-mark
$G run v9d --quiet --no-overlay --rootfs $R -- /bin/sh -c 'echo x > /etc/direct-mark' >/dev/null 2>&1
check "--no-overlay 는 이미지에 직접 쓴다" "sudo test -f $R/etc/direct-mark"
sudo rm -f $R/etc/direct-mark
$G run v9o --quiet --rootfs $R -- /bin/sh -c 'echo x > /etc/direct-mark' >/dev/null 2>&1
check "overlay 는 이미지에 남기지 않는다"  "! sudo test -e $R/etc/direct-mark"

# --- 정리 ---
for n in $B v9d v9o; do $G delete --force $n >/dev/null 2>&1; done
check "정리 후 gontainer overlay 마운트 없음" "! grep -q ' /var/lib/gontainer/[^/]*/merged ' /proc/self/mountinfo"
check "최종 이미지 파일 수 불변"     "[ \$(sudo find $R -xdev | wc -l) -eq $img_files ]"

[ $fail -eq 0 ] && echo "Stage 9 통과" || { echo "Stage 9 실패"; exit 1; }
