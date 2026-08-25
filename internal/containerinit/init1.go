package containerinit

import (
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

// Supervise 는 이 프로세스가 컨테이너의 PID 1 로 남아 사용자 명령을 감시한다.
//
// 왜 필요한가:
//
// PID 1 은 일반 프로세스에게 없는 두 가지 의무를 진다.
//
//  1. 좀비 수거. 부모가 먼저 죽은 프로세스는 PID 1 에게 재부모화된다. PID 1 이
//     wait 하지 않으면 그 프로세스가 끝났을 때 좀비로 남아 프로세스 테이블
//     엔트리를 계속 붙든다.
//
//  2. 시그널 처리. 커널은 pid namespace 의 init 에 SIGNAL_UNKILLABLE 을 걸어서,
//     핸들러를 등록하지 않은 시그널은 조상 namespace 에서 보내도 무시한다
//     (SIGKILL 만 예외). 핸들러를 등록해야 비로소 SIGTERM 이 전달된다.
//
// 그냥 exec 하면 사용자 명령이 PID 1 이 되고, 이 의무를 지는지 여부가 그
// 프로그램에 달리게 된다. sh 는 좀비를 수거해주고 sleep 은 하지 않는다.
// 런타임이 보장해야 할 성질이 우연에 맡겨지는 셈이다.
//
// tini, dumb-init 이 하는 일이며 docker run --init 이 붙여주는 것이 이것이다.
func Supervise(path string, args []string, trace func(string, ...any)) error {
	// 시그널 핸들러를 먼저 등록한다. 자식을 만든 뒤에 등록하면 그 사이에 온
	// 시그널을 놓친다. 인자 없이 부르면 잡을 수 있는 모든 시그널을 받는다.
	//
	// 커널은 pid namespace 의 init 에 SIGNAL_UNKILLABLE 을 걸어, disposition 이
	// SIG_DFL 인 시그널을 통째로 버린다(SIGKILL/SIGSTOP 제외). init 이 명시적으로
	// 원한 것이 아닌데 기본 동작으로 죽어 namespace 가 무너지는 것을 막기 위해서다.
	//
	// 다만 Go 런타임은 시작 시점에 이미 대부분의 시그널에 핸들러를 설치하므로,
	// Go 프로그램은 PID 1 이어도 이 보호를 받지 않는다(실측 확인). 따라서
	// signal.Notify 가 바꾸는 것은 "시그널이 도착하느냐" 가 아니라 "도착한 뒤
	// 어디로 가느냐" 다.
	//
	//	Notify 없음: 런타임이 감시자 없음을 확인 -> SIG_DFL 로 되돌려 재전송 -> 종료
	//	Notify 있음: 채널로 전달 -> 우리가 자식에게 forward 하고 정리
	//
	// SIGNAL_UNKILLABLE 이 실제로 문제가 되는 것은 --init 을 끄는 경로다. 그때
	// PID 1 은 사용자가 지정한 프로그램이고, sleep 같은 C 프로그램은 진짜로
	// SIG_DFL 이라 SIGTERM 이 버려진다. 부모가 유예 후 SIGKILL 로 승격하는
	// 이유가 이것이다 (cmd/gontainer/run.go).
	sigCh := make(chan os.Signal, 64)
	signal.Notify(sigCh)

	// os/exec 대신 ForkExec 을 직접 쓴다. os/exec 의 Wait 은 내부적으로 특정
	// pid 를 wait 하는데, 아래의 wait4(-1) 수거 루프와 서로 자식을 가로채는
	// 경합이 생긴다. PID 1 은 모든 자식을 자기가 거둬야 하므로 직접 다룬다.
	pid, err := syscall.ForkExec(path, args, &syscall.ProcAttr{
		Env:   os.Environ(),
		Files: []uintptr{0, 1, 2},
	})
	if err != nil {
		return fmt.Errorf("%s 실행: %w", path, err)
	}
	trace("PID 1 로 남아 감시 시작 — 사용자 명령은 PID %d", pid)

	go forwardSignals(sigCh, pid, trace)

	status, reaped := reapLoop(pid, trace)
	if reaped > 0 {
		trace("고아 프로세스 %d 개 수거", reaped)
	}

	// 자식의 종료 상태를 그대로 물려받는다. 컨테이너 밖에서 보면 PID 1 의
	// 종료 상태가 곧 컨테이너의 결과이므로, 여기서 정보를 잃으면 안 된다.
	if status.Signaled() {
		trace("사용자 명령이 시그널 %d (%v) 로 종료", int(status.Signal()), status.Signal())
		os.Exit(128 + int(status.Signal()))
	}
	os.Exit(status.ExitStatus())
	return nil // 도달하지 않는다
}

// forwardSignals 는 받은 시그널을 감시 대상에게 전달한다.
//
// SIGCHLD 는 전달하지 않는다. 자식이 죽었다는 알림이지 명령이 아니며,
// 전달하면 무의미한 시그널이 오간다.
func forwardSignals(sigCh <-chan os.Signal, pid int, trace func(string, ...any)) {
	for s := range sigCh {
		sig, ok := s.(syscall.Signal)
		if !ok || sig == syscall.SIGCHLD {
			continue
		}
		trace("시그널 %d (%v) 를 PID %d 에 전달", int(sig), sig, pid)
		_ = syscall.Kill(pid, sig)
	}
}

// reapLoop 는 종료한 자식을 모두 거둔다.
//
// wait4(-1) 은 "아무 자식이나" 를 기다린다. 감시 대상뿐 아니라 재부모화된
// 고아까지 전부 여기로 들어오며, 거두지 않으면 좀비가 된다.
//
// 감시 대상이 끝나면 그 상태를 들고 빠져나온다. 남은 고아는 pid namespace 가
// 무너지면서 커널이 정리한다 — PID 1 이 종료되면 namespace 안의 모든 프로세스에
// SIGKILL 이 간다.
func reapLoop(pid int, trace func(string, ...any)) (syscall.WaitStatus, int) {
	var target syscall.WaitStatus
	orphans := 0

	for {
		var ws syscall.WaitStatus
		wpid, err := syscall.Wait4(-1, &ws, 0, nil)
		switch {
		case errors.Is(err, syscall.EINTR):
			// 시그널 때문에 깬 것이므로 다시 기다린다.
			continue
		case errors.Is(err, syscall.ECHILD):
			// 자식이 하나도 없다. 감시 대상도 이미 거뒀다는 뜻이다.
			return target, orphans
		case err != nil:
			trace("wait4 오류: %v", err)
			return target, orphans
		}

		if wpid == pid {
			target = ws
			return target, orphans
		}
		// 감시 대상이 아니면 재부모화된 고아다. 거두기만 하고 넘어간다.
		orphans++
	}
}
