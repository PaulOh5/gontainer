package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// cmdDebug 는 학습용 관찰 도구다. 컨테이너 기능이 아니라, 설계상의 제약을
// 말이 아니라 실제 에러로 확인하기 위한 것이다.
func cmdDebug(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("사용법: gontainer debug <unshare-userns|chroot-escape>")
	}
	switch args[0] {
	case "unshare-userns":
		return debugUnshareUserns()
	case "chroot-escape":
		return debugChrootEscape()
	default:
		return fmt.Errorf("알 수 없는 debug 대상: %q", args[0])
	}
}

// debugUnshareUserns 는 Go 프로세스가 unshare(CLONE_NEWUSER) 를 쓸 수 없는 이유를
// 실제로 보여준다. 커널은 이 호출을 싱글스레드 프로세스에만 허용하는데,
// Go 런타임은 main() 진입 시점에 이미 여러 스레드를 띄워둔다.
func debugUnshareUserns() error {
	threads := readProcSelfStatus("Threads")
	fmt.Printf("현재 프로세스의 스레드 수: %s\n", threads)
	fmt.Printf("커널은 unshare(CLONE_NEWUSER) 를 스레드가 1개일 때만 허용한다.\n\n")

	err := syscall.Unshare(syscall.CLONE_NEWUSER)
	if err == nil {
		fmt.Println("예상 밖: unshare 가 성공했다. 스레드가 1개였을 수 있다.")
		return nil
	}
	fmt.Printf("unshare(CLONE_NEWUSER) 실패: %v (errno=%d)\n", err, err)
	fmt.Printf("\n그래서 gontainer 는 clone(2) 로 자식을 만들면서 동시에 namespace 를\n")
	fmt.Printf("생성한다. clone 은 fork 와 exec 사이의 싱글스레드 구간에서 일어나므로\n")
	fmt.Printf("이 제약을 받지 않는다. cmd/gontainer/run.go 의 SysProcAttr.Cloneflags 참고.\n")
	return nil
}

func readProcSelfStatus(key string) string {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return "<읽기 실패>"
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, key+":") {
			return strings.TrimSpace(strings.TrimPrefix(line, key+":"))
		}
	}
	return "<없음>"
}

// debugChrootEscape 는 chroot 가 격리 수단이 아님을 실제로 보여준다.
//
// chroot(2) 는 프로세스의 루트 포인터만 바꾼다. 현재 디렉터리는 건드리지 않으므로,
// 새 루트 바깥에 cwd 를 남겨둔 채 chroot 하면 그 cwd 에서 ".." 를 반복해 진짜
// 루트까지 걸어 올라갈 수 있다. 옛 루트가 마운트 트리에 그대로 있기 때문이다.
//
// pivot_root 는 옛 루트를 마운트 트리에서 떼어내므로 걸어갈 대상 자체가 없다.
// gontainer 가 chroot 대신 pivot_root 를 쓰는 이유다.
func debugChrootEscape() error {
	if os.Geteuid() != 0 {
		return fmt.Errorf("root 로 실행해야 합니다 (chroot 는 CAP_SYS_CHROOT 를 요구)")
	}

	jail, err := os.MkdirTemp("", "gontainer-jail-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(jail)
	inner := filepath.Join(jail, "root")
	if err := os.Mkdir(inner, 0o755); err != nil {
		return err
	}

	fmt.Printf("감옥 디렉터리: %s\n", inner)
	fmt.Printf("(비어 있다: %d 개 항목)\n\n", countEntries(inner))

	// 핵심: chroot 는 하되 cwd 는 감옥 바깥에 남겨둔다.
	if err := syscall.Chroot(inner); err != nil {
		return fmt.Errorf("chroot: %w", err)
	}
	fmt.Printf("chroot(%s) 완료. 이제 / 는 감옥이어야 한다.\n", inner)
	fmt.Printf("  / 의 항목 수: %d\n\n", countEntries("/"))

	// cwd 가 감옥 밖이므로 ".." 를 반복하면 진짜 루트에 닿는다.
	for i := 0; i < 1024; i++ {
		if err := syscall.Chdir(".."); err != nil {
			break
		}
	}
	if err := syscall.Chroot("."); err != nil {
		return fmt.Errorf("탈출용 chroot: %w", err)
	}

	fmt.Printf("\"..\" 를 반복한 뒤 chroot(\".\") 실행\n")
	fmt.Printf("  / 의 항목 수: %d\n", countEntries("/"))
	entries, _ := os.ReadDir("/")
	names := make([]string, 0, 8)
	for _, e := range entries {
		names = append(names, e.Name())
		if len(names) == 8 {
			break
		}
	}
	fmt.Printf("  / 의 내용: %s ...\n\n", strings.Join(names, " "))
	fmt.Printf("탈출 성공. chroot 는 격리 경계가 아니다.\n")
	fmt.Printf("pivot_root 는 옛 루트를 마운트 트리에서 분리하므로 이 경로가 존재하지 않는다.\n")
	return nil
}

func countEntries(path string) int {
	e, err := os.ReadDir(path)
	if err != nil {
		return -1
	}
	return len(e)
}
