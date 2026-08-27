# gontainer

밑바닥부터 Go로 만든 **unprivileged system container** 런타임.

`liblxc`나 `runc` 같은 기존 런타임을 쓰지 않고, 리눅스 커널이 제공하는 기능을
직접 호출해서 컨테이너를 만든다. 목표는 "컨테이너가 무엇으로 만들어지는가"를
한 겹씩 확인하는 것이라, 코드보다 **주석과 설계문서에 왜 그렇게 해야 하는지**가
더 많이 적혀 있다.

**system container**란 명령 하나가 아니라 **`systemd`가 PID 1로 부팅하는**
컨테이너다. 안에서 서비스가 돌고, `systemctl`이 동작하고, 가상머신처럼 다룬다.
Docker보다 LXC/Incus에 가깝다.

**unprivileged**란 컨테이너 안의 `root`(uid 0)가 호스트에서는 **uid 100000**인
평범한 사용자라는 뜻이다. 컨테이너를 탈출해도 호스트에 대한 권한이 없다.

```
$ sudo gontainer run web
web 시작됨 (pid 12345, 10.123.0.2)

$ sudo gontainer exec web -- systemctl is-system-running
running

$ sudo gontainer exec web -- id -u        # 컨테이너 안에서는 root
0
$ ps -o uid= -p 12345                     # 호스트에서 본 같은 프로세스
100000
```

## 무엇을 직접 구현했는가

| 기능 | 방법 |
|---|---|
| 격리 | namespace 7종 (`user`, `mnt`, `pid`, `net`, `uts`, `ipc`, `cgroup`) |
| 권한 | user namespace uid/gid 매핑 (컨테이너 0..65535 ↔ 호스트 100000..165535) |
| 루트 교체 | `pivot_root` (`chroot`가 아니다 — 옛 루트를 마운트 트리에서 떼어낸다) |
| 파일 소유권 | idmapped mount (`open_tree` + `mount_setattr(MOUNT_ATTR_IDMAP)`) |
| 이미지 공유 | overlayfs — 이미지는 읽기 전용 lower, 컨테이너마다 upper |
| 자원 제한 | cgroup v2 + `CLONE_INTO_CGROUP` (태어나는 순간부터 제한 안) |
| 네트워크 | veth + 브리지 + NAT, `netlink` 직접 호출 |
| 콘솔 | pty (`/dev/ptmx`) |
| 부팅 | `systemd`를 PID 1로. `SIGRTMIN+3`으로 정상 종료 |
| 생명주기 | 데몬화된 관리 프로세스, pid namespace inode로 생사 판별 |

설계 결정과 그 근거, 그리고 진행하면서 **틀린 것으로 판명나 정정한 내용**은
[docs/superpowers/specs/2026-08-18-gontainer-design.md](docs/superpowers/specs/2026-08-18-gontainer-design.md)에 전부 남아 있다.

## 요구사항

| 항목 | 필요한 이유 |
|---|---|
| Linux 5.19+ (6.8에서 개발) | idmapped mount(5.12), overlayfs의 idmapped lower layer(5.19) |
| cgroup v2 단일 계층 | Ubuntu 22.04 이상은 기본값 |
| Go 1.22+ | `SysProcAttr.UseCgroupFD` (`go.mod`은 1.26으로 선언되어 있다) |
| `util-linux` (`nsenter`) | `exec`이 user namespace 진입을 위임한다 |
| `iptables` | 컨테이너 바깥 통신용 MASQUERADE |
| **root 권한** | 아래 참고 |

### 왜 `sudo`가 필요한가

관리 프로세스는 root로 돌고, **컨테이너만** unprivileged다.

Ubuntu 24.04는 `kernel.apparmor_restrict_unprivileged_userns=1`이 기본이고,
`unprivileged_userns` 프로파일이 `audit deny capability`로 **모든 capability를
거부**한다. 비특권 사용자가 만든 user namespace 안에서는 `mount()` 계열이 전부
실패하므로, 완전 rootless 경로는 호스트의 AppArmor 설정 변경을 요구한다.
이 프로젝트는 그 변경 없이 진행할 수 있는 "root 관리자 + unprivileged 컨테이너"
모델을 택했다.

## 빌드

```bash
git clone <이 저장소> && cd lxc
go build -o gontainer ./cmd/gontainer
./gontainer version
```

의존성은 `golang.org/x/sys`와 `vishvananda/netlink` 둘뿐이고 cgo를 쓰지 않는다.

## rootfs 이미지 준비

Ubuntu cloud image의 rootfs tarball을 전개한다. systemd가 들어 있고 추가
의존성이 없다.

```bash
IMG=/var/lib/gontainer/images/ubuntu-24.04/rootfs
sudo mkdir -p $IMG

curl -L -o /tmp/ubuntu-24.04-root.tar.xz \
  https://cloud-images.ubuntu.com/releases/24.04/release/ubuntu-24.04-server-cloudimg-amd64-root.tar.xz

sudo tar -xpf /tmp/ubuntu-24.04-root.tar.xz --numeric-owner -C $IMG
```

약 218MB를 받아 1.3GB 정도로 전개된다. `--numeric-owner`는 tarball의 uid를
호스트 계정 이름으로 다시 해석하지 않게 한다 — 컨테이너의 소유권 체계가
호스트 `/etc/passwd`에 좌우되면 안 된다.

확인:

```bash
sudo readlink $IMG/sbin/init     # ../lib/systemd/systemd
sudo grep VERSION_ID $IMG/etc/os-release
```

이 경로가 `--rootfs`를 주지 않았을 때의 기본값이다. 이미지는 **읽기 전용으로
공유**되므로 컨테이너를 아무리 굴려도 변하지 않는다.

## 사용법

### 기본 흐름

```bash
sudo ./gontainer run web          # systemd 부팅 (백그라운드, 즉시 반환)
sudo ./gontainer list             # 목록
sudo ./gontainer exec web -- bash # 안으로 들어가기
sudo ./gontainer stop web         # 정지 (변경분은 남는다)
sudo ./gontainer delete web       # 삭제 (변경분까지 지운다)
```

`run`은 즉시 돌아오고 컨테이너는 백그라운드에서 계속 뜬다. systemd 부팅이
끝나는 데 5~10초 걸리므로 바로 `exec`하면 서비스가 아직 준비 중일 수 있다.

```bash
sudo ./gontainer exec web -- systemctl is-system-running   # running 이면 완료
```

### 자원 제한

```bash
sudo ./gontainer run web --memory 512M --pids 200 --cpu 50%
```

컨테이너 안에서 `/sys/fs/cgroup/memory.max` 등으로 그대로 보인다.

### 여러 개 띄우기

```bash
sudo ./gontainer run web
sudo ./gontainer run db
```

각자 `10.123.0.2`, `.3` … 을 받고 서로 통신된다. 같은 이미지를 공유하지만
파일시스템은 완전히 분리돼 있다.

### 일회성 실행

`--` 뒤에 명령을 주면 그 명령이 PID 1이 되고, 끝나면 컨테이너도 사라진다.

```bash
sudo ./gontainer run -- /bin/sh                    # 호스트 루트 그대로 (격리만)
sudo ./gontainer run tmp --rootfs $IMG -- /bin/bash
```

### 옵션

| 옵션 | 설명 |
|---|---|
| `--memory 512M` | 메모리 상한 |
| `--pids 200` | 프로세스 수 상한 |
| `--cpu 50%` | CPU 상한 (`1.5` 처럼 코어 수로도 가능) |
| `--hostname X` | hostname (기본은 컨테이너 이름) |
| `--rootfs PATH` | 쓸 이미지 |
| `--no-net` | 네트워크 없이 (격리된 빈 netns) |
| `--stop-timeout 30s` | 정지 유예 (기본 10초) |
| `--foreground` | 붙어서 부팅 로그를 실시간으로 본다 |
| `--quiet` | `[부모]`/`[자식]` 관찰 로그를 끈다 |
| `--no-overlay` | overlay 없이 이미지에 직접 마운트 (Stage 8까지의 동작) |
| `--init` | gontainer가 PID 1을 맡아 좀비를 수거한다 (비교 실험용) |

디버깅에는 `--foreground`가 제일 쓸모 있다. 단계별 관찰 로그와 systemd 부팅
과정이 그대로 흐르고 `Ctrl+C`로 끌 수 있다.

### 학습용 관찰 도구

```bash
gontainer debug unshare-userns    # user namespace 안팎의 uid/capability 비교
gontainer debug chroot-escape     # chroot 를 왜 쓰지 않는지 (탈출 시연)
```

## 파일이 놓이는 곳

```
/var/lib/gontainer/
├── images/ubuntu-24.04/rootfs/     공유 이미지 (읽기 전용)
├── net/leases/                     IP 할당 (파일 하나가 옥텟 하나)
└── <컨테이너 이름>/
    ├── state.json                  pid, IP, pid namespace inode …
    ├── spec.json                   run 에 준 설정
    ├── console.log                 부팅 로그 (gontainer logs 가 읽는다)
    ├── resolv.conf, hostname       컨테이너별로 bind mount 되는 파일
    ├── lower/                      이미지의 idmapped 사본 (읽기 전용)
    ├── upper/                      이 컨테이너의 변경분
    ├── work/                       overlayfs 작업 공간
    └── merged/                     겹친 결과 = 컨테이너의 루트
```

`stop`은 `lower`/`merged`를 언마운트만 하고 `upper`는 남긴다. 그래서 재시작해도
설치한 패키지와 고친 설정이 그대로다. `delete`가 디렉터리째 지운다.

호스트 쪽 자원은 브리지 `gontbr0`(`10.123.0.1/24`), veth `gv-<옥텟>`,
cgroup `/sys/fs/cgroup/gontainer/<이름>` 이다.

### 문제가 생기면

```bash
sudo ./gontainer list                        # STOPPED 면 죽은 것
sudo ./gontainer logs web                    # 죽은 이유
sudo ./gontainer delete --force web          # 강제 정리
```

정지된 컨테이너는 목록에 `STOPPED`로 **남는다** — 왜 죽었는지 `logs`로 볼 수
있게 일부러 그렇게 했다. `delete`해야 사라진다.

## 검증

단계마다 스모크 테스트가 있다. 전부 실제 컨테이너를 띄워 확인하며, 끝나면
자원을 정리한다.

```bash
for i in $(seq 0 9); do ./scripts/verify-stage$i.sh; done
```

| 스크립트 | 확인하는 것 |
|---|---|
| `verify-stage0.sh` | 빌드, `go vet`, `gofmt`, 이미지 존재 |
| `verify-stage1.sh` | user namespace, uid 매핑, capability |
| `verify-stage2.sh` | `pivot_root`, `/proc` `/sys`, 호스트가 안 보임 |
| `verify-stage3.sh` | idmapped mount, 소유권 양방향 변환 |
| `verify-stage4.sh` | cgroup v2 제한, OOM kill, `CLONE_INTO_CGROUP` |
| `verify-stage5.sh` | uts/ipc/cgroup ns, 좀비 수거, 시그널 전달 |
| `verify-stage6.sh` | veth, 브리지, NAT, DNS, 컨테이너 간 통신 |
| `verify-stage7.sh` | systemd 부팅, `/dev`, devpts, 콘솔 |
| `verify-stage8.sh` | `run`/`list`/`exec`/`logs`/`stop`/`delete`, 데몬화 |
| `verify-stage9.sh` | overlayfs — 이미지 불변, 격리, 변경분 유지 |

## 저장소 구조

패키지 경계의 원칙은 **"부모(호스트) 컨텍스트인가, 자식(컨테이너) 컨텍스트인가"**다.
`containerinit`만 자식 쪽이고 나머지는 전부 부모 쪽이다. 이 구분이 흐려지면
어느 namespace에서 도는 코드인지 알 수 없어져 디버깅이 불가능해진다.

```
cmd/gontainer/          CLI. run/lifecycle + 숨은 __init, __supervise 서브커맨드
internal/
├── container/          컨테이너 하나를 띄우고 기다리는 부모 쪽 본체
├── containerinit/      ★ 자식 쪽 코드 (re-exec 대상)
├── idmap/              uid/gid 매핑, idmapped mount 용 holder namespace
├── mountns/            propagation, pivot_root, /proc /sys /dev, idmapped mount
├── overlay/            이미지 공유 (lower/upper/work/merged)
├── cgroup/             cgroup v2 생성/제한/위임/정리
├── network/            veth, 브리지, netns 이동, NAT, DNS
├── console/            pty, 터미널 raw 모드
├── image/              이미지 레이아웃 준비
└── state/              실행 중인 컨테이너 정보의 디스크 표현
```

## 알려진 제약

- **`exec`이 `nsenter`에 의존한다.** `setns(CLONE_NEWUSER)`는 싱글스레드
  프로세스만 호출할 수 있는데 Go 런타임은 이미 멀티스레드다. 정석은 cgo
  constructor로 Go 런타임 시작 전에 `setns`하는 것(runc 방식)이지만 빌드가
  복잡해져 채택하지 않았다.
- **이미지 관리 명령이 없다.** tarball을 수동으로 전개해야 한다.
- **네트워크 대역이 `10.123.0.0/24`로 고정**이다. 호스트에서 이미 쓰는 대역이면
  충돌한다.
- **학습용 프로젝트다.** seccomp 필터, capability 제한, AppArmor 프로파일 같은
  실제 런타임의 방어층이 없다.
