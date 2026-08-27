# gontainer — Go로 만드는 unprivileged system container 런타임

- 작성일: 2026-08-18
- 상태: 설계 확정 대기
- 대상 호스트: Ubuntu 24.04.4 LTS, 커널 6.8.0-106-generic, x86_64

## 1. 목적

Go로 system container 런타임을 밑바닥부터 구현하면서 리눅스 컨테이너의 동작 원리를
직접 익힌다. 최종 산출물은 unprivileged 컨테이너 안에서 **systemd를 PID 1로 부팅**하고
`run / exec / list / stop / delete` 생명주기를 지원하는 CLI다.

기존 런타임(LXC, Incus, runc)을 호출하지 않는다. 같은 머신에서 Incus가 동작 중이므로
우리가 만든 컨테이너와 Incus 컨테이너를 나란히 비교하는 레퍼런스로 활용한다.

**비목표**: OCI 런타임 스펙 준수, 이미지 레지스트리, 멀티 아키텍처, 프로덕션 사용.

## 2. 사전 조사 결과 (실측)

설계에 앞서 호스트에서 검증한 사실이다. 이 결과가 아래 설계 결정의 근거다.

| 항목 | 결과 |
|---|---|
| `/etc/subuid`, `/etc/subgid` | `baro:100000:65536` |
| `newuidmap` / `newgidmap` | setuid 설치됨 (모델 A에서는 미사용, 3.1 참조) |
| cgroup 계층 | cgroup v2 단일 계층 (`cgroup2fs`) |
| cgroup 위임 | `user@1000.service`가 `baro` 소유, `cpu memory pids` 위임 (`cpuset` 없음) |
| idmapped mount | 커널 6.8이므로 `mount_setattr(MOUNT_ATTR_IDMAP)` 사용 가능 |
| unprivileged 네트워킹 도구 | `pasta`, `slirp4netns` 설치됨 (모델 A에서는 미사용) |
| Go | **미설치** |
| liblxc 개발 헤더 | 없음 (사용 안 함) |

### 2.1 AppArmor 제약 — 핵심 발견

Ubuntu 24.04는 `kernel.apparmor_restrict_unprivileged_userns=1`이 기본값이다.
`/etc/apparmor.d/unprivileged_userns` 프로파일의 내용:

```
profile unprivileged_userns {
     audit deny capability,
     ...
     allow userns,
}
```

`audit deny capability`는 CAP_SYS_ADMIN을 포함한 **모든 capability를 거부**한다.
비특권 프로세스가 user namespace를 만들면 이 프로파일로 강제 전환되므로,
그 안에서는 `mount()` 계열이 전부 실패한다.

실측 비교:

| userns 생성 주체 | AppArmor 프로파일 | CapEff | `mount()` |
|---|---|---|---|
| root | `unconfined` | `000001ffffffffff` | 성공 |
| 비특권 사용자 | `unprivileged_userns (enforce)` | 없음 | `Permission denied` |

```
$ unshare -Um --map-auto --map-root-user sh -c 'mount -t tmpfs none /mnt'
unshare: cannot change root filesystem propagation: Permission denied

$ sudo unshare -Um --map-root-user sh -c 'mount -t tmpfs none /mnt && echo MOUNT_OK'
MOUNT_OK
```

**결론**: 완전 rootless(관리 프로세스도 비특권) 경로는 전용 AppArmor 프로파일 설치라는
호스트 보안 설정 변경을 요구한다. 이 프로젝트는 그 변경 없이 진행 가능한
"root 관리자 + unprivileged 컨테이너" 모델을 택한다 (3.1 참조).

## 3. 설계 결정

### 3.1 권한 모델 — root 관리자 + unprivileged 컨테이너

`gontainer` 바이너리는 root로 실행하고, 컨테이너 내부의 uid 0은 호스트 uid 100000에
매핑한다. 이것이 LXC/Incus가 "unprivileged container"라고 부르는 기본 모델이다.

- 호스트 보안 설정 변경 불필요
- veth + bridge, idmapped mount, 전체 cgroup 트리, systemd PID 1이 모두 정석 경로로 동작
- 같은 머신의 Incus 컨테이너와 직접 비교 가능

매핑: 컨테이너 `0..65535` → 호스트 `100000..165535` (uid, gid 동일)

이 범위는 `/etc/subuid`의 `baro:100000:65536`과 일부러 동일하게 잡았다. root로 실행하므로
`newuidmap` / `newgidmap` setuid 헬퍼는 필요 없고 `/proc/<pid>/uid_map`에 직접 write하지만,
범위를 재사용하면 호스트에서 이미 예약된 구간이라 다른 용도와 충돌하지 않는다.

### 3.2 프로세스 구조 — self re-exec

Go 런타임은 `main()` 진입 시점에 이미 멀티스레드다. 반면 `unshare(CLONE_NEWUSER)`는
싱글스레드 프로세스만 호출할 수 있다. 따라서 in-process로 namespace를 만들 수 없고,
runc와 동일한 self re-exec 패턴이 강제된다.

```
gontainer run demo
  |
[parent]  spec 로드 -> rootfs 준비 -> cgroup 생성 -> veth pair 생성
  |
  +- exec.Command("/proc/self/exe", "__init")
  |     SysProcAttr{
  |       Cloneflags: CLONE_NEWUSER|NEWNS|NEWPID|NEWNET|NEWUTS|NEWIPC|NEWCGROUP,
  |       UseCgroupFD: true, CgroupFD: <fd>,      // clone3(CLONE_INTO_CGROUP)
  |     }
  |     + 동기화 파이프 2개 (parent->child "proceed", child->parent "error")
  |
[parent]  /proc/<pid>/uid_map, /proc/<pid>/gid_map 직접 write
[parent]  veth 한쪽을 자식 netns로 이동
[parent]  파이프로 "proceed" 전송
  |
[child]   매핑 완료 대기 -> mount 준비 -> pivot_root -> /proc /sys /dev
          -> sethostname -> exec /sbin/init        // systemd가 PID 1
```

> **Stage 1에서 정정됨.** 최초 설계는 "`SysProcAttr.UidMappings` 대신 uid_map을 직접
> write한다"였으나 이는 불가능한 선택지였다. 매핑은 **clone(2)과 exec(2) 사이**에
> 기록되어야 하는데, 그 구간은 사용자 코드가 도달할 수 없다.
>
> 이유가 두 겹이다. (1) 매핑 전의 자식은 호스트 uid 0이 매핑 범위 밖이라
> overflowuid(65534, nobody)로 보인다. (2) uid != 0인 프로세스가 exec하면
> capability가 전부 떨어진다 — clone된 자식은 새 user namespace에서 전체
> capability를 받지만 매핑되기 전에 exec이 일어나면 그 자리에서 잃는다.
> 부모가 나중에 uid_map을 써도 자식은 이미 nobody에 capability 0인 상태라
> `setuid(0)`조차 `EPERM`으로 실패한다 (실측 확인).
>
> 따라서 컨테이너 본체는 Go 런타임 경로를 쓴다.
>
> ```go
> SysProcAttr{
>     Cloneflags:                 CLONE_NEWUSER | ...,
>     UidMappings, GidMappings:   []SysProcIDMap{{0, 100000, 65536}},
>     GidMappingsEnableSetgroups: true,   // root이므로 deny 불필요, systemd가 요구
>     Credential:                 &Credential{Uid: 0, Gid: 0},
> }
> ```
>
> 런타임은 `clone -> 부모가 매핑 기록 -> setgroups/setgid/setuid -> exec` 순으로
> 처리한다. `Credential`이 없으면 매핑이 있어도 자식은 여전히 nobody다 —
> 매핑을 만드는 것과 그 안으로 들어가는 것은 별개의 일이다.
>
> 순서 통제는 별도의 **동기화 파이프**로 유지한다. 자식은 exec 직후 fd 3에서
> 1바이트를 기다리므로, 부모는 그 사이에 veth 이동 등 준비 작업을 할 수 있다.
>
> 살아 있는 프로세스에 매핑을 넣으려면 `/proc/<pid>/uid_map`에 직접 write하는
> 경로가 여전히 필요하다 — 3.3의 idmap holder가 그런 경우다. 다만 그 코드는
> 실제로 필요해지는 Stage 3에서 작성한다. 쓰이지 않는 코드를 미리 두면 검증되지
> 않은 채로 남아 잘못 참조되기 쉽다.

### 3.3 rootfs 소유권 — idmapped mount

rootfs tarball의 파일은 uid 0 소유로 전개된다. 컨테이너의 uid 0은 호스트 uid 100000이므로
그대로 두면 컨테이너 안에서 모든 파일이 `nobody` 소유로 보인다.

두 가지 해법 중 **idmapped mount**를 택한다.

| | chown -R | idmapped mount (채택) |
|---|---|---|
| 방식 | rootfs 전체를 100000:100000으로 변경 | 커널이 마운트 단위로 uid를 시프트 |
| 이미지 공유 | 불가 (컨테이너마다 사본 필요) | 가능 |
| 소요 시간 | rootfs 크기에 비례 | 상수 |
| 학습 가치 | 낮음 | `open_tree` / `mount_setattr` / `move_mount` |

구현 순서:

1. 매핑 전용 "holder" 프로세스를 `CLONE_NEWUSER`로 띄우고 uid_map을 써둔 뒤,
   `/proc/<holder>/ns/user` fd를 확보한다. (idmapped mount에는 userns fd가 필요한데,
   컨테이너 본체는 아직 없으므로 별도 holder가 필요하다. Incus도 같은 구조다.)
2. `open_tree(AT_FDCWD, rootfs, OPEN_TREE_CLONE|AT_RECURSIVE|OPEN_TREE_CLOEXEC)`
3. `mount_setattr(fd, "", AT_EMPTY_PATH|AT_RECURSIVE, {attr_set: MOUNT_ATTR_IDMAP, userns_fd: <holder fd>})`
4. `move_mount(fd, "", -1, target, MOVE_MOUNT_F_EMPTY_PATH)`

**ext4 지원 확인됨.** chown 폴백은 불필요해졌다.

> **Stage 3에서 추가로 밝혀진 것.**
>
> **전파 속성도 함께 못박아야 한다.** `open_tree(OPEN_TREE_CLONE)`은 원본의 전파
> 속성까지 복제한다. 부모의 mount namespace에서 `/`는 shared이므로 그 서브트리
> 복제본도 shared가 되고, 자식의 `MakeRootPrivate`는 그 시점에 존재하던 마운트만
> 끊으므로 나중에 `move_mount`로 들어온 이 마운트는 shared인 채로 남는다.
> 그 상태에서는 `pivot_root`가 `EINVAL`이다. `mount_setattr`의 `Propagation`
> 필드에 `MS_PRIVATE`를 함께 지정해 해결한다.
>
> **변환은 전부 0으로 만드는 것이 아니라 범위 시프트다.** 디스크의 uid 0은
> 컨테이너의 0으로, 33은 33으로, 1000은 1000으로 보인다. 이미지가 의도한
> 소유권 체계가 그대로 복원되며, `www-data`나 `ubuntu` 같은 계정이 살아 있어야
> Stage 7의 systemd 서비스들이 뜬다.
>
> **변환은 양방향이다.** 컨테이너 root가 만든 파일은 디스크에 uid 0으로 저장된다.
> 이미지의 소유권 체계가 일관되게 유지되므로 다른 매핑을 쓰는 컨테이너에서도
> 동일하게 root로 보인다 — 이미지 공유가 성립하는 이유다.

> **알려진 공백: 이미지 공유와 동시 쓰기.** idmapped mount는 하나의 이미지를 여러
> 컨테이너가 공유할 수 있게 하지만, 지금 설계 그대로면 두 컨테이너가 같은 파일에
> 쓰면 서로를 덮어쓴다. 실제 런타임은 overlayfs나 컨테이너별 사본으로 해결한다.
>
> **Stage 9로 분리했다.** Stage 8에서 컨테이너 여러 개를 동시에 돌리게 되었으나,
> 각 컨테이너가 같은 이미지에 직접 쓰는 상태는 그대로다. overlayfs로 이미지를
> lower(읽기 전용), 컨테이너별 디렉터리를 upper로 두는 것이 해법이며,
> idmapped overlayfs의 커널 지원 여부를 먼저 확인해야 한다.
>
> **Stage 6에서 이 공백이 예상보다 일찍, 다른 경로로 터졌다.** `DetachOldRoot`가
> 옛 루트를 분리한 뒤 빈 `.oldroot` 디렉터리를 `rmdir`했는데, Stage 3 이전에는
> 권한이 없어 늘 실패하던 그 호출이 idmapped mount 이후 **성공하기 시작했다**.
> 그 결과 컨테이너 하나가 공유 이미지에서 `.oldroot`를 지워버려, 동시에 실행 중인
> 다른 컨테이너의 `pivot_root`가 `ENOENT`로 깨졌다.
>
> 교훈은 "권한이 없어 실패하던 코드"가 권한이 생기는 순간 조용히 활성화된다는
> 것이다. `.oldroot`는 이미지 레이아웃의 일부로 `image.Prepare`가 관리하며,
> 컨테이너는 건드리지 않는다.
>
> **Stage 9에서 해소되었다.** 이미지는 overlayfs의 lower가 되어 읽기 전용으로만
> 쓰인다. 컨테이너의 모든 쓰기는 자기 upper로 간다. 3.6 참고.

### 3.6 이미지 공유 — overlayfs

이미지 하나를 여러 컨테이너가 공유하되, 쓰기는 컨테이너별로 격리한다.

```
이미지 ──idmap──> <상태>/lower ─┐
<상태>/upper (chown 100000) ────┼──overlay──> <상태>/merged ──> pivot_root
<상태>/work ────────────────────┘
```

| 레이어 | 역할 |
|---|---|
| lower | 이미지의 idmapped 사본. 읽기 전용, 공유 |
| upper | 컨테이너별 변경분. `stop` 후에도 남고 `delete`가 지운다 |
| work | overlayfs가 원자적 연산에 쓰는 자리. upper와 같은 파일시스템이어야 한다 |
| merged | 겹쳐 보이는 결과. 컨테이너의 루트 |

> **매핑을 overlay 결과가 아니라 lower에 건다.** 자연스러운 순서는 overlay를
> 먼저 쌓고 그 위에 idmapped mount를 거는 것이지만, 커널이 거부한다. overlayfs
> 슈퍼블록은 idmapped mount의 대상이 아니라 `mount_setattr(MOUNT_ATTR_IDMAP)`이
> `EINVAL`이다 (6.8에서 실측).
>
> ```
> mount --bind -o X-mount.idmap=0:100000:65536 <overlay> <target>
> -> filesystem was mounted, but failed to attach idmapping
> ```
>
> 그래서 순서를 뒤집는다. overlayfs는 5.19부터 idmapped lower layer를 지원한다.
> 그러면 merged 자체에는 매핑이 필요 없다 — 이미지의 파일은 lower의 매핑을 거쳐
> 이미 100000으로 보이고, 컨테이너가 새로 쓰는 파일은 애초에 100000으로 만들어진다.
> 마지막 100000 -> 0 변환은 user namespace가 해준다.

> **upper는 마운트 전에 chown해야 한다.** upper 루트의 소유권이 그대로 컨테이너
> `/`의 소유권이 된다(루트는 upper가 늘 존재하므로 lower의 매핑이 아니라 upper가
> 이긴다). 호스트 root 소유로 두면 컨테이너가 `/`에 아무것도 만들 수 없다.
> 마운트한 뒤에 chown하면 이미 만들어진 merged의 속성에 반영되지 않는다.

> **Stage 3과 달라지는 점: 컨테이너가 쓴 파일의 디스크 소유권.** 직접 마운트에서는
> idmapped mount가 양방향으로 변환해 디스크에 uid 0으로 저장되었다. overlay에서는
> upper가 idmapped가 아니므로 100000으로 저장된다. 컨테이너가 보는 값은 그대로
> 0이고, 오히려 호스트 root가 컨테이너의 파일을 소유하지 않게 되어 낫다.

> **whiteout은 컨테이너의 권한이 아니라 마운트한 쪽의 권한으로 만들어진다.**
> lower의 파일을 지우면 upper에 `c 0 0` 문자 장치가 생기는데, 컨테이너에는
> 호스트 `CAP_MKNOD`가 없다. overlayfs가 마운트 시점의 자격(호스트 root)을
> 기억했다가 upper 조작에 쓰기 때문에 동작한다.

> **upper는 `stop` 후에도 남긴다.** 그래서 컨테이너가 상태를 가진다 — 재시작해도
> 설치한 패키지와 고친 설정이 그대로다. LXC와 Docker도 같다. 지우는 것은
> `delete`의 일이다.

> **정리는 부모의 책임이다.** overlay와 lower는 부모가 호스트의 mount namespace에
> 만든다. 자식의 mount namespace가 사라져도 그것은 남으므로 `cleanups`에 등록한다.
> 관리 프로세스가 SIGKILL로 죽어 정리가 돌지 못한 경우를 대비해 `delete`도 먼저
> 언마운트한다 — 마운트된 채로 상태 디렉터리를 지우면 삭제가 merged를 통과한다.

### 3.4 /dev 구성 — 이미지의 노드를 그대로 사용

> **Stage 2에서 정정했다가 Stage 7에서 원래 설계로 되돌렸다.**
>
> Stage 2에서는 "이미 존재하는 노드를 여는 데는 제약이 없으니 tmpfs와 bind
> mount가 불필요하다"고 판단했다. 단순한 명령을 실행하는 데는 맞는 판단이었다.
>
> 그러나 **systemd는 `/dev`가 마운트 포인트일 것을 요구한다.** systemd의
> `mount_setup`은 이미 마운트된 경로는 건너뛰지만, 그렇지 않으면 `devtmpfs`를
> 직접 올리려 하고 user namespace 안에서는 그것이 `EPERM`이다.
>
> ```
> Failed to mount devtmpfs (type devtmpfs) on /dev: Operation not permitted
> [!!!!!!] Failed to mount API filesystems.
> ```
>
> 교훈은 "이 제약은 우회할 수 있다"와 "이 구조가 필요하다"가 다른 문제라는 것이다.
> `mknod`가 막힌다는 전제는 처음부터 맞았고, 결론(tmpfs + bind mount)도 맞았다.
> Stage 2에서 그 결론이 불필요해 보였던 것은 systemd를 아직 띄우지 않았기 때문이다.

`/dev`는 tmpfs로 올리고 필요한 것을 채운다 (`internal/mountns/dev.go`).

- tmpfs `mode=755,size=64k`
- bind mount: `null`, `zero`, `full`, `random`, `urandom`, `tty`
- `console`: 부모가 할당한 pty slave를 bind mount
- symlink: `fd`, `stdin`, `stdout`, `stderr` → `/proc/self/fd/*`
- `devpts`: `newinstance,ptmxmode=0666,mode=0620,gid=5` (pivot_root 이후)
- `/dev/shm`: tmpfs (pivot_root 이후)
- `/dev/ptmx`: `/dev/pts/ptmx`를 bind mount

### 3.5 네트워크 — 전용 브리지 gontbr0

`incusbr0`을 재사용하지 않고 `gontbr0`을 직접 만든다. 브리지 생성 / 주소 할당 /
NAT / forwarding 설정까지 직접 다루는 것이 학습 목표이며, Incus와 자원이 섞이지 않아
정리가 깔끔하다.

- 대역: `10.123.0.0/24`, 게이트웨이 `10.123.0.1`

> **Stage 6에서 정정됨.** 최초 설계의 `10.100.0.0/24`는 이 호스트에서
> WireGuard 인터페이스(`flex-wg-node0`)가 이미 쓰고 있었다. 대역 충돌은
> 조용히 라우팅을 망가뜨리므로 하드코딩 전에 반드시 확인해야 한다.
- 주소 할당: 정적 (DHCP 서버는 범위 밖)
- 구현은 2단계: **(a)** `os/exec`로 `ip` 명령을 호출해 먼저 동작시키고,
  **(b)** `github.com/vishvananda/netlink`로 교체하며 차이를 확인한다.
  네트워크 문제와 netlink API 문제가 동시에 터지는 상황을 피하기 위함이다.

### 3.6 rootfs 이미지

`https://cloud-images.ubuntu.com/releases/24.04/release/ubuntu-24.04-server-cloudimg-amd64-root.tar.xz`
(약 218MB, 응답 확인됨). tar로 바로 전개되고 추가 의존성이 없으며 systemd를 포함한다.

## 4. 저장소 구조

```
/home/baro/lxc/
├── go.mod                         module github.com/baro/gontainer
├── cmd/gontainer/main.go          CLI 진입점 (+ 숨은 __init 서브커맨드)
├── internal/
│   ├── spec/                      컨테이너 설정 JSON: name, rootfs, idmap, limits, net
│   ├── idmap/                     subuid 파싱, 매핑 계산, uid_map/gid_map write
│   ├── image/                     rootfs 다운로드 및 전개
│   ├── mountns/                   propagation, bind, pivot_root, /proc /sys /dev, idmapped mount
│   ├── cgroup/                    cgroup v2 생성/제한/정리
│   ├── network/                   veth, bridge, netns 이동, NAT
│   ├── container/                 생명주기 + state 저장
│   └── containerinit/             자식 프로세스 쪽 코드 (re-exec 대상)
├── scripts/verify-stage*.sh       단계별 스모크 테스트
└── docs/superpowers/specs/
```

패키지 경계의 원칙은 **"부모 컨텍스트에서 호출되는가, 자식 컨텍스트에서 호출되는가"**다.
`containerinit`만 자식 쪽이고 나머지는 전부 부모 쪽이다. 이 구분이 흐려지면
"어느 namespace에서 도는 코드인지" 알 수 없어져 디버깅이 불가능해진다.

컨테이너 상태: `/var/lib/gontainer/<name>/state.json` (init PID, ns 경로, 할당 IP, cgroup 경로)

## 5. 구현 단계

각 단계는 **돌아가는 결과물 + 검증 명령**으로 끝난다. 진행 방식은 단계마다
`원리 설명 -> 구현 -> 실제 실행으로 검증`이다.

### Stage 0 — 준비

- Go 설치: 공식 tarball을 `/usr/local/go`에 설치 (apt의 1.22보다 최신).
  `SysProcAttr.UseCgroupFD`가 Go 1.22 이상을 요구한다 (Stage 4에서 실제 확인).
- `go.mod`, CLI 스켈레톤, `golang.org/x/sys/unix` 의존성
- rootfs 다운로드 및 전개
- **검증**: `gontainer version`, `ls rootfs/sbin/init`

### Stage 1 — user namespace + idmap

- 학습: `CLONE_NEWUSER`, uid_map 포맷(`<inner> <outer> <count>`), `setgroups` 규칙,
  `/etc/subuid`, self re-exec 패턴, Go 멀티스레드 제약
- 구현: `internal/idmap`, `internal/containerinit` 골격, 동기화 파이프
- **검증**: 컨테이너에서 `id` -> uid 0 / 호스트에서 `ps -o uid` -> 100000 /
  `cat /proc/<pid>/uid_map` 내용 확인

### Stage 2 — mount namespace + pivot_root

- 학습: mount propagation(`MS_PRIVATE`를 왜 먼저 걸어야 하는가), bind mount,
  `pivot_root` vs `chroot`, old root 분리
- 구현: `internal/mountns` — `MS_PRIVATE` -> rootfs self-bind -> `pivot_root` ->
  `/proc` `/sys` 마운트 -> old root `MNT_DETACH`
- **검증**: 컨테이너에서 `cat /etc/os-release` -> Ubuntu 24.04 /
  호스트 `mount` 출력이 오염되지 않았는지 확인

> **PID/NET namespace가 이 단계로 앞당겨졌다.** 커널은 user namespace 안에서
> procfs를 마운트할 때 **pid namespace를 소유한 user namespace**에서
> `CAP_SYS_ADMIN`을 요구하고, sysfs에 대해서는 **net namespace**에 같은 조건을
> 요구한다. 새 user namespace는 자기와 함께 생성된 namespace만 소유하므로,
> `CLONE_NEWPID`와 `CLONE_NEWNET`을 같은 `clone` 호출에 넣지 않으면 `/proc`과
> `/sys` 둘 다 `EPERM`이다. 실측으로 정확히 갈렸다.
>
> | 추가 namespace | `/proc` | `/sys` |
> |---|---|---|
> | 없음 | EPERM | EPERM |
> | `pid` | 성공 | EPERM |
> | `net` | EPERM | 성공 |
> | `pid` + `net` | 성공 | 성공 |
>
> 따라서 Stage 5와 6에서는 namespace **생성**이 아니라 그 namespace를 쓸모 있게
> 만드는 작업만 남는다.

> **`pivot_root`의 put_old 디렉터리는 부모가 만든다.** 자식은 컨테이너 root
> (호스트 100000)라서 호스트 root 소유인 rootfs에 디렉터리를 만들 수 없다.
> `cmd/gontainer/run.go`의 `prepareRootfs`가 담당한다. 같은 이유로 컨테이너는
> rootfs 어디에도 쓸 수 없다 — 이 제약이 Stage 3의 동기다.

### Stage 3 — idmapped mount

- 학습: rootfs 소유권 문제의 본질, `open_tree` / `mount_setattr` / `move_mount`,
  userns fd가 필요한 이유, LXC가 과거에 chown하던 이유
- 구현: idmap holder 프로세스, `internal/mountns`의 idmapped 경로

> **작업 주체가 부모와 자식으로 갈린다.** `mount_setattr(MOUNT_ATTR_IDMAP)`은
> 그 파일시스템이 마운트된 user namespace에서 `CAP_SYS_ADMIN`을 요구한다.
> rootfs가 놓인 ext4는 호스트 root가 initial user namespace에서 마운트한
> 것이므로 **자식은 만들 수 없다**. 반대로 `move_mount`를 부모가 하면 호스트의
> 마운트 트리를 오염시킨다. 그래서 부모가 만들어 `ExtraFiles`로 fd를 넘기고
> 자식이 거는 구조가 된다 (`syncR`이 fd 3, mount fd가 fd 4).
>
> `move_mount`의 결과가 곧 마운트 포인트이므로 `pivot_root`용 self-bind가
> 불필요해진다.
- **검증**: 호스트 `ls -n rootfs` -> uid 0 / 컨테이너 `ls -n /` -> uid 0 (chown 없이) /
  `stat` 비교

### Stage 4 — cgroup v2

- 학습: 통합 계층, `cgroup.subtree_control`, no-internal-process 규칙,
  `memory.max` / `pids.max` / `cpu.max`, `CLONE_INTO_CGROUP`
- 구현: `internal/cgroup`, `--memory` / `--pids` / `--cpu` / `--name` 플래그
- **검증**: `--memory 32M`로 실행 후 메모리 초과 유발 -> OOM kill 확인,
  `memory.peak` 관찰

> **cgroup 레이아웃.** no-internal-process 규칙 때문에 두 단계로 나뉜다.
>
> ```
> /sys/fs/cgroup/gontainer/          <- 컨트롤러 위임만. 프로세스 0개
> /sys/fs/cgroup/gontainer/<name>/   <- 프로세스가 여기 들어간다
> ```
>
> 호스트의 루트 cgroup은 `subtree_control`에 모든 컨트롤러가 이미 켜져 있어
> 호스트 설정 변경 없이 `gontainer` 디렉터리를 만들 수 있었다.

> **`memory.swap.max`도 함께 막아야 한다.** `memory.max`만 걸면 상한을 넘겨도
> OOM이 나지 않고 스왑으로 샌다. 제한의 의미를 분명히 하려면 둘 다 필요하다.

> **부모의 시그널 처리를 여기서 추가했다.** 부모가 SIGTERM으로 죽으면 `defer`가
> 실행되지 않아 cgroup 디렉터리가 누수된다. 시그널을 가로채 자식에게 전달하고
> 정상 종료 경로를 타게 했다.
>
> 그런데 전달만으로는 끝나지 않았다. 커널은 pid namespace의 init에
> `SIGNAL_UNKILLABLE`을 걸어서, **핸들러를 등록하지 않은 시그널은 조상
> namespace에서 보내도 무시한다** (`SIGKILL`만 예외). 컨테이너 PID 1에 시그널
> 핸들러가 없는 현재 상태에서는 SIGTERM이 그대로 무시되어 부모가 60초를
> 매달렸다. 유예 3초 후 `SIGKILL`로 승격하도록 했다.
>
> Stage 5에서 PID 1이 시그널을 제대로 다루게 되면 이 승격은 예외 경로가 된다.
> 이것이 Stage 2에서 기록한 "PID 1인데 PID 1 노릇을 안 한다"는 부채의 첫 증상이다.

> **`cgroup.kill`로 정리를 튼튼하게 했다.** 고아 프로세스가 남으면 `rmdir`이
> `EBUSY`다. `cgroup.kill`에 `1`을 쓰면 하위까지 포함해 그 안의 모든 프로세스에
> `SIGKILL`이 간다. pid를 하나씩 읽어 죽이는 것과 달리 읽는 사이에 fork된
> 프로세스를 놓치지 않는다.

### Stage 5 — 나머지 namespace + PID 1 의무

- 학습: uts / ipc / cgroup namespace, 좀비 프로세스 수거,
  PID 1은 기본 시그널 동작이 없다는 점
  (pid namespace 생성 자체는 Stage 2에서 이미 이루어졌다)
- 구현: `containerinit`에 `wait4(-1)` 수거 루프와 시그널 전달
- **검증**: 고아 프로세스를 만들어 좀비가 남지 않는지 확인 /
  SIGTERM이 SIGKILL 승격 없이 처리되는지 확인

> **PID 1의 의무는 namespace 기능이 아니다.** pid namespace는 `CLONE_NEWPID`
> 한 줄로 격리가 완성된다 — 추가 코드가 필요 없다. Stage 5가 다루는 것은
> 그 자리에 앉은 프로세스가 져야 할 **책임**이며, 성격이 다른 문제다.
>
> | | 만들면 격리 완성 | 만든 뒤 구성 필요 |
> |---|---|---|
> | | pid, ipc, uts | mnt (pivot_root), net (veth) |
>
> `exec`으로 사용자 명령을 PID 1로 만들면 이 의무를 지는지가 그 프로그램에
> 달린다. `sh`는 좀비를 수거해주고 `sleep`은 하지 않는다 — 런타임이 보장해야
> 할 성질이 우연에 맡겨진다.

> **`--init` 플래그로 두 경로를 모두 둔다** (Docker 방식, 기본 off).
>
> systemd는 스스로 PID 1 노릇을 완벽히 하며, 오히려 감시자를 끼우면 자신이
> PID 1이 아니게 되어 동작하지 않는다. 따라서 Stage 7은 `--init` 없이 `exec`
> 경로를 쓴다. 두 경로를 다 만들어두면 좀비 재현과 해소를 나란히 비교할 수 있다.
>
> ```
> --init 끔: containerinit ──exec──> 사용자 명령 (PID 1)
> --init 켬: containerinit (PID 1) ──fork──> 사용자 명령 (PID 2)
>              ├ wait4(-1) 수거 루프
>              └ 시그널 전달
> ```
>
> `os/exec` 대신 `syscall.ForkExec`을 쓴다. `os/exec`의 `Wait`은 특정 pid를
> 기다리는데, `wait4(-1)` 수거 루프와 서로 자식을 가로채는 경합이 생긴다.
>
> **`SIGNAL_UNKILLABLE`과 `signal.Notify`의 관계는 직관과 다르다.** 커널은
> pid namespace의 init에 대해 disposition이 `SIG_DFL`인 시그널을 버린다
> (`SIGKILL`/`SIGSTOP` 제외). init이 명시적으로 원한 것이 아닌데 기본 동작으로
> 죽어 namespace가 무너지는 것을 막기 위해서다.
>
> 그런데 **Go 런타임은 시작 시점에 이미 대부분의 시그널에 핸들러를 설치**하므로,
> Go 프로그램은 PID 1이어도 이 보호를 받지 않는다. 실측으로 확인했다 —
> `signal.Notify`를 전혀 부르지 않은 Go 프로그램을 PID 1로 두고 SIGTERM을
> 보내면 죽고, 같은 조건의 `/bin/sleep`은 살아남는다.
>
> 따라서 `signal.Notify`가 바꾸는 것은 "시그널이 도착하느냐"가 아니라 "도착한
> 뒤 어디로 가느냐"다. 없으면 런타임이 `SIG_DFL`로 되돌려 재전송해 종료하고,
> 있으면 채널로 와서 우리가 처리한다.
>
> `SIGNAL_UNKILLABLE`이 실제로 문제가 되는 것은 `--init`을 끄는 경로다. 그때
> PID 1은 사용자가 지정한 프로그램이고, `sleep` 같은 C 프로그램은 진짜로
> `SIG_DFL`이라 SIGTERM이 버려진다. Stage 4의 SIGKILL 승격이 필요한 이유다.
>
> 실측: SIGTERM 응답이 4017ms(승격 대기) → 1015ms(즉시)로 줄었다.

> **cgroup 위임은 chown이다.** cgroup namespace를 켜고 `/sys/fs/cgroup`에
> cgroup2를 올리면 컨테이너가 자기 cgroup을 `/`로 본다. 다만 마운트만으로는
> 읽기만 가능하다 — 디렉터리가 호스트 root 소유이기 때문이다. cgroupfs는
> idmapped mount를 지원하지 않으므로 `chown`이 유일한 방법이며, 디렉터리와
> `cgroup.procs` / `cgroup.subtree_control` / `cgroup.threads`만 넘긴다.
> `memory.max` 같은 제한 파일을 넘기면 컨테이너가 자기 제한을 풀 수 있다.
>
> 위임의 결과로 **정리가 재귀적이어야 한다.** 컨테이너가 하위 cgroup을 만들 수
> 있게 되었고, cgroup 디렉터리는 자식이 전부 사라진 뒤에야 `rmdir`된다.
> `os.RemoveAll`은 쓸 수 없다 — 안의 제어 파일은 커널이 만든 것이라 지울 수
> 없기 때문에 디렉터리만 후위 순회로 지워야 한다.

### Stage 6 — veth + bridge

- 학습: veth pair, netns 간 인터페이스 이동, 브리지, NAT, ip_forward
  (net namespace 생성 자체는 Stage 2에서 이미 이루어졌다. 여기서는 그 안에
  인터페이스를 넣고 경로를 만드는 일을 한다)
- 구현: `internal/network` — (a) `ip` 명령 호출 -> (b) netlink 라이브러리로 교체
- **검증**: 컨테이너에서 `ping -c1 8.8.8.8` / 호스트 <-> 컨테이너 양방향 통신 /
  `gontbr0`에 veth가 붙었는지 확인

> **veth의 컨테이너 쪽 끝은 임시 이름으로 만들어야 한다.** veth는 생성 시점에
> **양쪽 끝이 모두 호스트 netns에 존재한다**. 최종 이름인 `eth0`을 바로 쓰면
> 호스트의 물리 `eth0`과 충돌해 `EEXIST`다. 임시 이름(`gvc-<n>`)으로 만들어
> netns로 옮긴 뒤 `eth0`으로 바꾼다.

> **`ip` 명령 → netlink 교체의 차이.**
>
> | | `ip` 명령 | netlink |
> |---|---|---|
> | 오류 | 문자열 파싱 (`RTNETLINK answers: File exists`) | errno 직접 |
> | 다른 netns 설정 | `nsenter`로 프로세스 추가 생성 | `NewHandleAt`으로 핸들만 생성 |
> | 프로세스 | 호출마다 fork+exec | 없음 |
>
> `netlink.NewHandleAt`은 **호출 스레드의 namespace를 바꾸지 않는다.** 스레드를
> 고정(`LockOSThread`)하거나 되돌릴 필요가 없어 Go 런타임과 충돌하지 않는다.
>
> NAT는 netfilter 소관이라 netlink로 다룰 수 없다. `iptables` 호출 두 곳이 남는다.

> **DNS는 이미지를 고치지 않고 bind mount로 덮어씌운다.** 이미지는 여러
> 컨테이너가 공유하므로 `/etc/resolv.conf`에 직접 쓰면 서로를 덮어쓴다.
> 컨테이너별 파일을 만들어 `pivot_root` **이전에** `<rootfs>/etc/resolv.conf`로
> bind mount한다 — 루트를 바꾼 뒤에는 소스가 있는 호스트 경로에 닿을 수 없다.
>
> 호스트의 `/etc/resolv.conf`를 그대로 복사하면 안 된다. systemd-resolved를 쓰는
> 호스트에서 그것은 `127.0.0.53`(로컬 스텁)을 가리키는데, 컨테이너는 자기
> network namespace 안에 있어 호스트의 루프백에 닿을 수 없다. 실제 업스트림은
> `/run/systemd/resolve/resolv.conf`에 있다.

### Stage 7 — systemd PID 1

- 학습: systemd가 컨테이너에서 요구하는 조건들
  - `container=` 환경변수 (없으면 systemd가 실기기로 오인)
  - `/run`, `/run/lock` tmpfs
  - cgroup namespace 안의 쓰기 가능한 `/sys/fs/cgroup`
  - 3.4의 `/dev` 구성
  - `SIGRTMIN+3`(37) = poweroff 규약
- 구현: `containerinit`의 systemd 전용 준비 경로
- **검증**: `systemctl is-system-running` = running, 실패 유닛 0개,
  `journalctl` 동작, SIGRTMIN+3으로 정상 종료

> **콘솔에는 pty가 필요하다.** systemd는 부팅 메시지와 오류를 `/dev/console`에
> 쓴다. 이미지의 `/dev/console`은 char device(5,1)이고 그것을 열면 호스트의 시스템
> 콘솔로 이어지므로, 실행한 터미널에는 아무것도 보이지 않는다. 실제로 systemd가
> 조용히 255로 죽는 것처럼 보였고, 원인을 못 보는 상태로 한참을 헤맸다.
>
> 표준 출력을 그대로 `/dev/console`에 bind mount할 수는 없다. bind mount의 소스는
> 파일시스템 상의 경로여야 하는데 표준 출력은 대개 **익명 파이프**이고 파이프에는
> 경로가 없다(`EINVAL`). pty의 slave는 `/dev/pts/N`이라는 실재하는 장치 파일이므로
> bind mount할 수 있다. systemd-nspawn과 LXC도 같은 방식이다.
>
> pty 관련해서 걸린 것 두 가지:
> - **slave를 컨테이너 uid로 `chown`해야 한다.** 호스트 root 소유에 모드 0620이라
>   그대로 두면 컨테이너가 자기 콘솔에 쓸 수 없다(`EACCES`). cgroup 위임과 같은
>   상황이며, devpts도 idmapped mount를 지원하지 않아 `chown`이 답이다.
> - **부모가 slave를 너무 일찍 닫으면 안 된다.** 자식은 `pivot_root` 직전에야
>   slave를 bind mount하는데, 그 전에 부모가 닫으면 slave를 연 프로세스가 0이 되어
>   master 읽기가 `EIO`로 끝난다. 이후 콘솔 출력이 통째로 사라진다.

> **컨테이너에서 성립하지 않는 유닛은 마스킹한다.** 마스킹은 유닛 파일을
> `/dev/null`로 향하는 심볼릭 링크로 덮는 것이고, `/run/systemd/system`에 만든다.
> `/run`은 우리가 올린 tmpfs라 컨테이너마다 독립적이고 이미지를 오염시키지 않으며,
> systemd의 유닛 검색 경로에서 `/usr/lib`보다 우선한다.
>
> | 유닛 | 이유 |
> |---|---|
> | `sys-kernel-{config,debug,tracing}.mount` | 해당 파일시스템을 userns에서 마운트할 수 없다 |
> | `systemd-remount-fs.service` | 컨테이너의 루트는 호스트가 관리한다 |
> | `systemd-networkd-wait-online.service` | eth0을 gontainer가 직접 설정하므로 networkd가 관리 대상으로 보지 않아 **영원히 대기한다** |
> | `proc-sys-fs-binfmt_misc.automount` | 컨테이너에서 지원되지 않는다 |
>
> 마스킹은 systemd를 띄울 때만 한다. 실행할 명령의 basename이 `systemd` 또는
> `init`인지로 판단한다.

> **`SIGRTMIN+3`의 실제 번호는 libc가 정한다.** systemd는 PID 1일 때 SIGTERM을
> 무시하고, 종료 요청으로 `SIGRTMIN+3`(poweroff)을 받는다. glibc는 32, 33을 스레드
> 구현에 예약하고 34부터 내주므로 실제 번호는 **37**이다. Go의 `syscall` 패키지에는
> 실시간 시그널 상수가 없어 직접 계산한다.

> **종료 유예 3초는 system container에 부족했다.** Stage 4에서 정한 값인데, 그때는
> PID 1이 단일 프로세스라 충분했다. systemd는 서비스 수십 개를 순서대로 정지시켜야
> 하고 부팅 직후일수록 오래 걸린다 — 실측으로 부팅 3초 시점에 종료가 3.6초,
> 8초 시점에 1.0초, 15초 시점에 0.7초였다. `--stop-timeout`으로 설정 가능하게 하고
> 기본값을 Docker와 같은 10초로 바꿨다.

> **예상과 달랐던 것: `systemd-resolved`와 bind mount의 충돌은 없었다.** Stage 6에서
> "resolved가 `/etc/resolv.conf`를 자기 스텁으로 바꾸려다 실패할 것"이라 예상했으나,
> resolved는 active 상태로 뜨고 우리가 bind mount한 파일도 그대로 유지되며 이름
> 해석도 정상이었다. 마운트된 파일은 교체할 수 없으므로 resolved가 조용히 포기한
> 것으로 보인다.

### Stage 8 — 생명주기 완성

- 학습: `setns`, PID namespace는 setns 후 fork가 필요하다는 점, state 관리,
  데몬화(컨테이너가 실행 프로세스보다 오래 사는 구조)
- 구현: `run <name>`(백그라운드), `exec`, `list`, `logs`,
  `stop`(SIGRTMIN+3 -> 타임아웃 -> SIGKILL), `delete`

> **CLI 모델을 LXC 쪽으로 정했다.** Stage 7까지의 `run -- <cmd>`는 Docker 모델
> (명령이 곧 PID 1)이었으나, 이 프로젝트의 목표는 system container다.
>
> ```
> gontainer run web              # 이미지의 init 을 백그라운드로 부팅
> gontainer run web -- /bin/sh   # 명령을 PID 1 로 포그라운드 실행 (일회성)
> ```
>
> `--`의 유무로 갈린다. `flag` 패키지가 `--`를 소비해버려 그것이 있었는지 알 수
> 없으므로 파싱 전에 직접 자른다. 또한 `flag`는 첫 비플래그 인자에서 파싱을
> 멈추므로, 사람에게 자연스러운 `run web --memory 1G` 순서를 받으려면 이름을
> 먼저 떼어내야 한다.
>
> 일회성 경로를 남긴 이유는 Stage 1~7의 검증 스크립트가 전부 그것을 쓰고,
> Stage 5의 `--init` 비교 실험에도 필요하기 때문이다.

> **데몬화: 컨테이너가 실행 프로세스보다 오래 살아야 한다.** 그냥 반환하면 pty
> master가 닫히고 `cleanups`가 돌아 cgroup·veth가 정리된다. 컨테이너만 남기고
> 부모만 빠질 수 없으므로, 붙잡고 있을 프로세스가 따로 필요하다.
>
> 자기 자신을 `__supervise <name>`으로 다시 실행해 그 역할을 맡긴다. Docker의
> `containerd-shim`, LXC의 monitor와 같은 자리다. `Setsid`로 새 세션을 만들어
> 호출한 셸의 SIGHUP과 끊고, 콘솔 출력은 `console.log`로 받는다.
>
> `run`은 상태 파일이 생기기를 기다린다 — 그것이 "떴다"는 신호다. 실패하면
> 로그를 그대로 보여준다. 관리 프로세스는 백그라운드라 오류를 볼 다른 경로가 없다.

> **pid만으로는 생사를 판별할 수 없다.** pid는 재사용되므로 죽은 컨테이너의 번호를
> 다른 프로세스가 물려받으면 살아있는 것으로 오인한다. **pid namespace의 inode
> 번호**를 함께 기록해 대조한다. namespace가 사라지면 그 inode는 다시 쓰이지 않는다.

> **정지와 정리는 다른 시점이다.** 컨테이너 PID 1이 죽어도 cgroup·veth·lease는
> 아직 남아 있다 — 정리는 관리 프로세스가 하기 때문이다. `stop`이 PID 1의 죽음만
> 보고 반환하면, 곧바로 이어지는 `delete`나 재실행이 남아 있는 자원과 부딪힌다.
> 상태에 관리 프로세스의 pid를 함께 기록해 그것까지 기다린다.

> **정지된 컨테이너의 상태 파일은 지우지 않는다.** 지우면 목록에서 통째로 사라져
> 왜 죽었는지 확인할 길이 없어진다. `Alive()`가 생사를 정확히 판별하므로 파일이
> 남아 있어도 STOPPED로 표시된다. 흔적은 `delete`가 지운다.

> **`sethostname`만으로는 부족하다.** systemd가 부팅하면서 `/etc/hostname`을 읽어
> 다시 설정하므로 이미지에 적힌 이름(`ubuntu`)으로 돌아간다. `resolv.conf`와 같이
> 컨테이너별 파일을 만들어 bind mount한다.
- **`exec` 구현 방식**: `setns(CLONE_NEWUSER)` 역시 싱글스레드 프로세스만 호출할 수 있어
  순수 Go로는 user namespace 참여가 불가능하다 (3.2와 같은 제약). **util-linux `nsenter`에
  위임**한다 — 싱글스레드 C 프로그램이므로 제약을 받지 않고, cgo 없이 즉시 동작한다.
  `lxc-attach`가 하는 일과 실질적으로 같다.
  대안 두 가지는 채택하지 않되 이유를 기록해둔다.
  - cgo constructor로 Go 런타임 시작 전에 setns (runc 방식): 정석이지만 cgo를 도입해야 하고
    빌드가 복잡해진다. 시간이 남으면 마지막에 교체 과제로 시도한다.
  - user namespace를 건너뛰고 나머지 ns만 진입: 구현은 가장 쉬우나 exec된 프로세스가
    호스트 root 권한으로 돌아 컨테이너의 권한 모델을 깨뜨린다.
- **검증**: run -> exec -> list -> stop -> delete 전체 왕복, 자원 잔여물 없음

> **대화형 `exec`은 호스트 터미널을 raw 모드로 바꿔야 한다.** pty를 붙이면 에코를
> 하는 주체가 둘이 된다 — 호스트 터미널의 로컬 에코와 컨테이너 pty의 에코. 입력이
> 두 번 보이고, 호스트가 canonical 모드라 줄 단위로 모아 보내므로 탭 완성과 화살표
> 키도 동작하지 않는다.
>
> 호스트에서 `ECHO`, `ICANON`, `ISIG`, `OPOST`를 끄고 바이트를 그대로 흘려보낸다.
> 그 역할은 컨테이너 쪽 pty가 맡는다. 창 크기도 복사해야 하며(`TIOCSWINSZ`),
> `SIGWINCH`를 받으면 다시 알려준다. 되돌리는 것은 `os.Exit` 경로에서도 해야 한다 —
> raw인 채로 두면 셸로 돌아왔을 때 입력이 보이지 않는다.
>
> 표준 입력이 터미널이 아니면 pty를 만들지 않는다. pty에는 EOF를 전달할 방법이
> 없어 파이프로 입력을 주면 안쪽 셸이 프롬프트에서 영영 기다린다.

### Stage 9 — 이미지 공유 (overlayfs)

- 학습: overlayfs의 레이어 구조, copy-up과 whiteout, idmapped lower layer,
  user namespace에서 물려받은 마운트의 제약
- 구현: `internal/overlay`, `--no-overlay`(예전 동작), `delete`가 쓰기 레이어까지 정리
- 설계는 3.6 참고
- **검증**: 이미지 불변, 컨테이너 간 격리, 재시작 후 변경 유지, 마운트 잔여 없음

> **user namespace 안에서는 물려받은 마운트에 `pivot_root`를 할 수 없다.**
> overlay의 merged는 부모가 호스트에서 만들므로 자식에게는 물려받은 마운트다.
> 마운트 포인트가 맞는데도 `pivot_root`가 `EINVAL`이었다.
>
> user namespace와 함께 만들어진 mount namespace는 부모에게서 물려받은 마운트를
> 전부 잠근다(`MNT_LOCKED`). 안에 감춰진 마운트를 드러내는 통로가 되기 때문이다.
>
> 그래서 `PivotRoot`의 조건은 "이미 마운트 포인트인가"가 아니라 **"이 mount
> namespace 안에서 만들어진 마운트인가"** 다. self-bind가 답이 되는 이유도
> "마운트 포인트로 만들어서"가 아니라 **"이 namespace 소속의 잠기지 않은 마운트를
> 새로 만들어서"** 였다. Stage 2부터 있던 코드의 진짜 이유를 여기서 알게 되었다.
>
> ```
> unshare -U -m -r  ->  pivot_root <물려받은 overlay>   EINVAL
> unshare -U -m -r  ->  mount --rbind X X; pivot_root X  OK
> ```

> **Stage 2, 3의 검증 스크립트를 `--no-overlay`로 고정했다.** 그 스크립트들이
> 확인하는 것은 이미지에 직접 마운트하는 경로다. 기본이 바뀌었다고 검사를
> 고치면 원래 검증하던 것이 사라진다. overlay 쪽은 `verify-stage9.sh`가 본다.

## 6. 에러 처리

**cleanup 스택**: 각 단계에서 생성한 자원(cgroup 디렉터리, veth, 마운트, state 디렉터리)을
`defer`로 역순 해제한다. 중간 실패 시 호스트에 잔여물이 남지 않아야 한다.
이 장치가 없으면 반복 실행 과정에서 veth와 cgroup이 계속 누적된다.

**자식 -> 부모 에러 전파**: 자식은 `pivot_root` 전후로 stderr를 신뢰할 수 없다.
전용 파이프로 에러 문자열을 부모에 전달하고, 부모는 자식이 죽었을 때 그 문자열을 보고한다.

## 7. 테스트

대부분의 코드가 root 권한과 커널 기능을 요구하므로 순수 단위 테스트로는 커버되지 않는다.
두 층으로 나눈다.

- **`go test`** — 순수 함수만: subuid 파싱, 매핑 계산, spec 검증, cgroup 값 포맷팅
- **`scripts/verify-stageN.sh`** — 실제로 컨테이너를 띄우고 호스트와 컨테이너 양쪽에서
  관찰하는 스모크 테스트. 단계가 쌓여도 이전 단계가 깨지지 않았는지 확인하는 회귀 장치다.

## 8. 세션 분할

| 세션 | 범위 |
|---|---|
| 1 | Stage 0-2 (준비, user ns, pivot_root) |
| 2 | Stage 3-5 (idmapped mount, cgroup, PID 1) |
| 3 | Stage 6-7 (네트워크, systemd) |
| 4 | Stage 8 (생명주기 완성) |
| 5 | Stage 9 (이미지 공유 — overlayfs) |

각 세션 끝에 동작하는 결과물이 남는다.

구현 계획(implementation plan)은 세션 단위로 따로 작성한다. 8개 단계를 한 계획에 담으면
너무 커서 검토가 불가능하고, 앞 단계의 실측 결과가 뒤 단계 설계를 바꾸기 때문이다.
**우선 세션 1 (Stage 0-2)에 대한 계획만 작성한다.**
