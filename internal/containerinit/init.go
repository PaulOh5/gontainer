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
	"strings"
	"syscall"
)

// Subcommand 는 gontainer 가 자기 자신을 컨테이너의 첫 프로세스로 re-exec 할 때
// 쓰는 숨은 argv[1] 이다. 사용자가 직접 호출할 일은 없다.
const Subcommand = "__init"

// EnvQuiet 가 설정되면 관찰 로그를 출력하지 않는다.
const EnvQuiet = "GONTAINER_QUIET"

// syncFD 는 부모가 ExtraFiles[0] 으로 넘겨준 동기화 파이프의 fd 다.
// 0,1,2 가 stdin/stdout/stderr 이므로 첫 ExtraFiles 는 3 이 된다.
const syncFD = 3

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

	path, err := exec.LookPath(args[0])
	if err != nil {
		return fmt.Errorf("%s 를 찾을 수 없음: %w", args[0], err)
	}
	trace("exec %s", path)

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
