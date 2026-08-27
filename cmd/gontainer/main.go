// Command gontainer is a from-scratch unprivileged system container runtime.
//
// 이 바이너리는 두 가지 역할로 실행된다.
//
//   - 부모: 호스트에서 도는 관리자. namespace/cgroup/네트워크를 준비한다.
//   - 자식: "gontainer __init" 으로 자기 자신을 re-exec 한 것. 새로 만들어진
//     namespace 안에서 돌며, 최종적으로 컨테이너의 /sbin/init 으로 교체된다.
//
// Go 런타임은 main() 진입 시점에 이미 멀티스레드인데 unshare(CLONE_NEWUSER)는
// 싱글스레드 프로세스만 호출할 수 있다. 그래서 in-process 로 namespace 를 만들 수
// 없고, 이 re-exec 구조가 강제된다. 자세한 내용은 internal/containerinit 참고.
package main

import (
	"fmt"
	"os"

	"github.com/baro/gontainer/internal/containerinit"
	"github.com/baro/gontainer/internal/idmap"
)

const version = "0.1.0-stage8"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "gontainer: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		usage(os.Stderr)
		return fmt.Errorf("서브커맨드가 필요합니다")
	}

	switch args[0] {
	case idmap.HolderSubcommand:
		// idmap holder. 매핑만 들고 대기하는 껍데기 프로세스다.
		return idmap.RunHolder()

	case containerinit.Subcommand:
		// 여기부터는 자식 컨텍스트다. 호스트가 아니라 새 namespace 안이다.
		return containerinit.Run(args[1:])

	case SuperviseSubcommand:
		// 백그라운드 관리 프로세스. 사용자가 직접 부를 일은 없다.
		return cmdSupervise(args[1:])

	case "run":
		return cmdRun(args[1:])

	case "list", "ls":
		return cmdList(args[1:])

	case "exec":
		return cmdExec(args[1:])

	case "stop":
		return cmdStop(args[1:])

	case "delete", "rm":
		return cmdDelete(args[1:])

	case "logs":
		return cmdLogs(args[1:])

	case "debug":
		return cmdDebug(args[1:])

	case "version":
		fmt.Printf("gontainer %s (go %s)\n", version, goVersion())
		return nil

	case "help", "-h", "--help":
		usage(os.Stdout)
		return nil

	default:
		return fmt.Errorf("알 수 없는 서브커맨드: %q (gontainer help 참고)", args[0])
	}
}

func usage(w *os.File) {
	fmt.Fprint(w, `gontainer - 밑바닥부터 만드는 unprivileged system container 런타임

사용법:
  gontainer <command> [args]

명령:
  run <name>            이미지의 init 을 백그라운드로 부팅 (system container)
  run [<name>] -- <cmd> 명령을 PID 1 로 포그라운드 실행 (일회성)
  list                  컨테이너 목록
  exec <name> -- <cmd>  실행 중인 컨테이너에서 명령 실행
  logs <name>           컨테이너 콘솔 로그
  stop <name>           컨테이너 정지
  delete <name>         컨테이너 삭제
  debug <target>        학습용 관찰 도구
  version               버전 출력
  help                  이 도움말

이 바이너리는 root 로 실행해야 한다. 컨테이너 내부의 uid 0 은 호스트 uid 100000 에
매핑된다 (unprivileged container).
`)
}
