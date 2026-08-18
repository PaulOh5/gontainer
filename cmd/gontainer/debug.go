package main

import (
	"fmt"
	"os"
	"strings"
	"syscall"
)

// cmdDebug 는 학습용 관찰 도구다. 컨테이너 기능이 아니라, 설계상의 제약을
// 말이 아니라 실제 에러로 확인하기 위한 것이다.
func cmdDebug(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("사용법: gontainer debug unshare-userns")
	}
	switch args[0] {
	case "unshare-userns":
		return debugUnshareUserns()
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
