// Package containerinit 는 자식 프로세스 쪽에서 도는 코드를 담는다.
//
// 중요: 이 패키지의 코드만 자식 컨텍스트에서 실행된다. 나머지 internal/* 패키지는
// 전부 부모(호스트) 쪽이다. 이 경계를 흐리면 어떤 코드가 어느 namespace 에서
// 도는지 알 수 없게 되어 디버깅이 사실상 불가능해진다.
//
// 자식이 깨어난 시점의 상태:
//   - clone(2) 로 새 namespace 들이 이미 만들어져 있다.
//   - 하지만 uid_map 은 아직 비어 있다. 부모가 써주기를 기다려야 한다.
//     매핑 전에는 uid/gid 가 overflow 값(보통 65534 nobody)으로 보인다.
//   - 따라서 fd 3 의 동기화 파이프에서 신호를 받은 뒤에 일을 시작한다.
package containerinit

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/baro/gontainer/internal/mountns"
)

// Subcommand 는 gontainer 가 자기 자신을 컨테이너의 첫 프로세스로 re-exec 할 때
// 쓰는 숨은 argv[1] 이다. 사용자가 직접 호출할 일은 없다.
const Subcommand = "__init"

// EnvQuiet 가 설정되면 관찰 로그를 출력하지 않는다.
const EnvQuiet = "GONTAINER_QUIET"

// EnvRootfs 는 컨테이너 루트로 쓸 디렉터리다. 비어 있으면 루트를 바꾸지 않는다.
// argv 는 사용자가 실행할 명령이 차지하므로 환경변수로 넘긴다.
const EnvRootfs = "GONTAINER_ROOTFS"

// EnvHostname 은 컨테이너의 hostname 이다.
const EnvHostname = "GONTAINER_HOSTNAME"

// EnvInit 가 설정되면 이 프로세스가 PID 1 로 남아 사용자 명령을 감시한다.
// 비어 있으면 사용자 명령으로 exec 하여 그것이 PID 1 이 된다.
const EnvInit = "GONTAINER_INIT"

// EnvResolvConf 는 컨테이너의 /etc/resolv.conf 로 bind mount 할 파일이다.
// 이미지 안의 파일을 고치지 않는 이유는 이미지가 공유 자원이기 때문이다.
const EnvResolvConf = "GONTAINER_RESOLV_CONF"

// EnvHostnameFile 은 컨테이너의 /etc/hostname 으로 bind mount 할 파일이다.
//
// sethostname 만으로는 부족하다. systemd 는 부팅하면서 /etc/hostname 을 읽어
// 다시 설정하므로, 그것을 바꾸지 않으면 이미지에 적힌 이름(ubuntu)으로 돌아간다.
const EnvHostnameFile = "GONTAINER_HOSTNAME_FILE"

// syncFD 는 부모의 진행 신호를 기다리는 파이프다. 언제나 첫 ExtraFiles 이므로
// 고정이다 (0,1,2 가 stdin/stdout/stderr 이므로 ExtraFiles[0] 은 fd 3).
const syncFD = 3

// 나머지 fd 는 옵션에 따라 있을 수도 없을 수도 있어 번호가 고정되지 않는다.
// 슬라이스 순서에 의존하면 옵션 조합이 바뀔 때 조용히 어긋나므로, 부모가
// 실제 번호를 환경변수로 알려준다.
const EnvRootfsFD = "GONTAINER_FD_ROOTFS" // idmapped mount

// EnvConsole 은 컨테이너의 /dev/console 로 쓸 pty slave 의 경로다.
// fd 가 아니라 경로인 이유는 mountns.BindConsole 주석 참고.
const EnvConsole = "GONTAINER_CONSOLE"

// fdFromEnv 는 환경변수에 담긴 fd 번호를 읽는다. 없으면 -1 이다.
func fdFromEnv(name string) int {
	v := os.Getenv(name)
	if v == "" {
		return -1
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return -1
	}
	return n
}

// Run 은 자식 컨텍스트의 진입점이다. 성공하면 돌아오지 않는다 (exec 으로 교체됨).
func Run(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("실행할 명령이 지정되지 않았습니다")
	}

	quiet := os.Getenv(EnvQuiet) != ""
	trace := func(format string, a ...any) {
		if !quiet {
			fmt.Fprintf(os.Stderr, "[자식] "+format+"\n", a...)
		}
	}

	// 매핑 전 상태. 여기서 65534 가 나오는 것이 정상이다.
	// 여기 도달했다는 것은 Go 런타임이 이미 매핑과 자격 전환을 끝냈다는 뜻이다.
	// clone -> 매핑 -> setuid -> exec 이 전부 이 코드보다 먼저 일어난다.
	trace("진입: uid=%d gid=%d caps=%s", os.Getuid(), os.Getgid(), effectiveCaps())

	sync := os.NewFile(syncFD, "sync-pipe")
	if sync == nil {
		return fmt.Errorf("동기화 파이프(fd %d)를 열 수 없습니다", syncFD)
	}
	if _, err := io.ReadFull(sync, make([]byte, 1)); err != nil {
		// EOF 는 부모가 매핑에 실패하고 죽었다는 뜻이다.
		return fmt.Errorf("부모의 진행 신호를 받지 못함: %w", err)
	}
	sync.Close()

	trace("동기화 완료: uid=%d gid=%d caps=%s", os.Getuid(), os.Getgid(), effectiveCaps())

	// hostname 은 uts namespace 에 속한다. 설정하려면 그 namespace 를 소유한
	// user namespace 에서 CAP_SYS_ADMIN 이 있어야 하는데, 우리가 만든
	// namespace 이므로 갖고 있다.
	if hn := os.Getenv(EnvHostname); hn != "" {
		if err := syscall.Sethostname([]byte(hn)); err != nil {
			return fmt.Errorf("sethostname(%q): %w", hn, err)
		}
		trace("hostname 설정: %s", hn)
	}

	// 마운트 트리 구성. 여기부터는 새 mount namespace 안이다.
	if err := setupMounts(trace); err != nil {
		return err
	}

	path, err := exec.LookPath(args[0])
	if err != nil {
		return fmt.Errorf("%s 를 찾을 수 없음: %w", args[0], err)
	}

	// systemd 를 띄우는 경우에만 컨테이너에서 성립하지 않는 유닛을 마스킹한다.
	// /run 이 이미 tmpfs 로 올라와 있어야 한다.
	if looksLikeSystemd(path) {
		if err := maskSystemdUnits(trace); err != nil {
			return err
		}
	}

	// 여기서 두 갈래로 나뉜다.
	//
	//   --init 켬: 이 프로세스가 PID 1 로 남아 사용자 명령을 감시한다.
	//              좀비 수거와 시그널 전달을 우리가 보장한다.
	//   --init 끔: 사용자 명령으로 exec 하여 그것이 PID 1 이 된다.
	//              PID 1 의 의무는 그 프로그램의 책임이 된다 (runc 의 기본 동작).
	//
	// systemd 처럼 스스로 PID 1 노릇을 완벽히 하는 프로그램은 후자가 맞다.
	// 오히려 감시자를 끼우면 systemd 가 PID 1 이 아니게 되어 동작하지 않는다.
	if os.Getenv(EnvInit) != "" {
		return Supervise(path, args, trace)
	}

	trace("exec %s (이 명령이 PID 1 이 된다)", path)

	// syscall.Exec 은 현재 프로세스를 대상 프로그램으로 교체한다.
	// 성공하면 이 아래로 돌아오지 않는다.
	return syscall.Exec(path, args, os.Environ())
}

// effectiveCaps 는 /proc/self/status 의 CapEff 값을 읽는다. 관찰용이다.
func effectiveCaps() string {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return "<읽기 실패>"
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "CapEff:") {
			return strings.TrimSpace(strings.TrimPrefix(line, "CapEff:"))
		}
	}
	return "<없음>"
}

// setupMounts 는 컨테이너의 마운트 트리를 구성한다.
//
// 순서가 전부다.
//  1. 전파 차단 — 안 하면 이후 모든 마운트가 호스트로 샌다. pivot_root 의 전제조건.
//  2. pivot_root — 루트 교체. 이 시점엔 아직 /.oldroot 로 호스트가 다 보인다.
//  3. API 파일시스템 — /proc 이 호스트 것이면 격리가 무의미하다.
//  4. old root 분리 — 여기서 격리가 완성된다.
func setupMounts(trace func(string, ...any)) error {
	if err := mountns.MakeRootPrivate(); err != nil {
		return err
	}
	trace("마운트 전파 차단 (MS_REC|MS_PRIVATE)")

	rootfs := os.Getenv(EnvRootfs)
	if rootfs == "" {
		trace("rootfs 미지정 — 루트를 바꾸지 않는다 (호스트 파일시스템 그대로)")
		return nil
	}

	// --no-overlay 인 경우, 부모가 만들어 넘긴 idmapped mount 를 여기서 건다.
	// 이 시점부터 컨테이너는 이미지 파일을 자기 uid 체계로 보게 된다.
	//
	// overlay(기본)에서는 부모가 호스트에서 이미 겹쳐두었으므로 할 일이 없다.
	// 다만 그렇게 물려받은 마운트에는 pivot_root 를 할 수 없다 — mountedHere
	// 인자의 의미가 그것이다. mountns.PivotRoot 주석 참고.
	mountedHere := false
	if fd := fdFromEnv(EnvRootfsFD); fd >= 0 {
		if err := mountns.AttachIdmappedRoot(fd, rootfs); err != nil {
			return err
		}
		_ = syscall.Close(fd)
		mountedHere = true
		trace("idmapped mount 부착 완료 — 이미지 소유권이 컨테이너 기준으로 변환된다")
	}

	// 컨테이너별 파일을 덮어씌운다. pivot_root 보다 먼저여야 한다 — 루트를
	// 바꾸고 나면 소스가 있는 호스트 경로에 닿을 수 없다.
	if rc := os.Getenv(EnvResolvConf); rc != "" {
		if err := mountns.BindFile(rc, filepath.Join(rootfs, "etc/resolv.conf"), trace); err != nil {
			return err
		}
	}
	if hf := os.Getenv(EnvHostnameFile); hf != "" {
		if err := mountns.BindFile(hf, filepath.Join(rootfs, "etc/hostname"), trace); err != nil {
			return err
		}
	}
	// /dev 를 tmpfs 로 만들고 장치를 채운다. pivot_root 보다 먼저여야 한다 —
	// 소스가 호스트의 /dev 이기 때문이다.
	if err := mountns.MountDev(rootfs, os.Getenv(EnvConsole), trace); err != nil {
		return err
	}

	if err := mountns.PivotRoot(rootfs, mountedHere); err != nil {
		return err
	}
	trace("pivot_root 완료: %s", rootfs)

	if err := mountns.MountAPIFilesystems(trace); err != nil {
		return fmt.Errorf("API 파일시스템 마운트: %w", err)
	}

	// 실행 시점에만 존재해야 하는 마운트들. 이미지의 정적인 내용과 달리
	// 이전 실행의 흔적을 물려받으면 안 되는 것들이다.
	if err := mountns.MountContainerRuntime(trace); err != nil {
		return err
	}

	// cgroup namespace 안에서 cgroup2 를 올린다. CLONE_NEWCGROUP 덕분에
	// 컨테이너는 자기 cgroup 을 / 로 보게 되며, 호스트 경로가 노출되지 않는다.
	// 부모가 이 cgroup 을 컨테이너 uid 로 chown 해두었으므로 쓰기도 가능하다.
	if err := mountns.MountCgroup(trace); err != nil {
		return err
	}

	if err := mountns.DetachOldRoot(); err != nil {
		return err
	}
	trace("old root 분리 완료 — 호스트 파일시스템이 더 이상 보이지 않는다")
	return nil
}
