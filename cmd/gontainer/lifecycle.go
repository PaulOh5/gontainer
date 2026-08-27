package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/baro/gontainer/internal/console"
	"github.com/baro/gontainer/internal/container"
	"github.com/baro/gontainer/internal/overlay"
	"github.com/baro/gontainer/internal/state"
)

// cmdList 는 기록된 컨테이너를 표로 보여준다.
func cmdList(args []string) error {
	all, err := state.List()
	if err != nil {
		return err
	}
	if len(all) == 0 {
		fmt.Println("실행 중인 컨테이너가 없습니다.")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tSTATUS\tPID\tIP\tUPTIME\tCOMMAND")
	for _, s := range all {
		up := "-"
		if s.Alive() {
			up = time.Since(s.StartedAt).Truncate(time.Second).String()
		}
		fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\t%s\n",
			s.Name, s.Status(), s.Pid, orDash(s.IP), up, strings.Join(s.Command, " "))
	}
	return w.Flush()
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// cmdStop 은 컨테이너에 종료를 요청하고 끝날 때까지 기다린다.
func cmdStop(args []string) error {
	name, rest := takeName(args)
	fs := flag.NewFlagSet("stop", flag.ContinueOnError)
	timeout := fs.Duration("timeout", container.DefaultStopTimeout,
		"이 시간 안에 끝나지 않으면 SIGKILL")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	if name == "" {
		name, _ = takeName(fs.Args())
	}
	if name == "" {
		return errors.New("사용법: gontainer stop <이름> [--timeout D]")
	}

	st, err := state.Load(name)
	if err != nil {
		return err
	}
	if !st.Alive() {
		fmt.Printf("%s 은(는) 이미 정지 상태입니다.\n", name)
		return nil
	}

	// systemd 는 SIGTERM 을 무시하므로 자기 규약대로 보낸다.
	sig := syscall.SIGTERM
	if len(st.Command) > 0 && container.IsSystemd(st.Command[0]) {
		sig = container.SigPowerOff
	}
	if err := syscall.Kill(st.Pid, sig); err != nil {
		return fmt.Errorf("%s 에 시그널 전송: %w", name, err)
	}

	deadline := time.Now().Add(*timeout)
	for time.Now().Before(deadline) {
		// 컨테이너 PID 1 이 죽는 것과 자원이 정리되는 것은 다른 시점이다.
		// 정리는 관리 프로세스가 하므로 그것까지 끝나야 완전히 정지된 것이다.
		// 여기서 기다리지 않으면 곧바로 이어지는 delete 나 재실행이 아직
		// 남아 있는 cgroup, veth 와 부딪힌다.
		if !st.Alive() && !st.SupervisorAlive() {
			fmt.Printf("%s 정지됨\n", name)
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}

	// 유예를 넘겼다. PID 1 에 시그널 핸들러가 없거나 정지가 오래 걸리는 경우다.
	fmt.Fprintf(os.Stderr, "%v 안에 끝나지 않아 SIGKILL 로 승격합니다\n", *timeout)
	if err := syscall.Kill(st.Pid, syscall.SIGKILL); err != nil {
		return fmt.Errorf("%s 강제 종료: %w", name, err)
	}
	for i := 0; i < 50; i++ {
		if !st.Alive() && !st.SupervisorAlive() {
			fmt.Printf("%s 정지됨 (강제)\n", name)
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("%s 가 종료되지 않았습니다", name)
}

// cmdDelete 는 정지된 컨테이너의 흔적을 지운다.
func cmdDelete(args []string) error {
	name, rest := takeName(args)
	fs := flag.NewFlagSet("delete", flag.ContinueOnError)
	force := fs.Bool("force", false, "실행 중이면 먼저 정지시킨다")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	if name == "" {
		name, _ = takeName(fs.Args())
	}
	if name == "" {
		return errors.New("사용법: gontainer delete <이름> [--force]")
	}

	if st, err := state.Load(name); err == nil && st.Alive() {
		if !*force {
			return fmt.Errorf("%s 이(가) 실행 중입니다. 먼저 stop 하거나 --force 를 쓰세요", name)
		}
		if err := cmdStop([]string{name}); err != nil {
			return err
		}
	}
	// 상태 디렉터리 안에 overlay 의 merged 가 있다. 관리 프로세스가 SIGKILL 로
	// 죽어 정리가 돌지 못했다면 아직 마운트된 채일 수 있고, 그대로 지우면 삭제가
	// merged 를 통과해 컨테이너 파일시스템 안으로 들어간다. 먼저 걷어낸다.
	if err := overlay.Cleanup(state.Dir(name)); err != nil {
		return err
	}
	if err := state.RemoveAll(name); err != nil {
		return err
	}
	fmt.Printf("%s 삭제됨\n", name)
	return nil
}

// cmdLogs 는 관리 프로세스가 모은 콘솔 출력을 보여준다.
func cmdLogs(args []string) error {
	if len(args) != 1 {
		return errors.New("사용법: gontainer logs <이름>")
	}
	f, err := os.Open(state.Dir(args[0]) + "/console.log")
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("%s 의 로그가 없습니다", args[0])
		}
		return err
	}
	defer f.Close()
	_, err = io.Copy(os.Stdout, f)
	return err
}

// cmdExec 는 실행 중인 컨테이너 안에서 명령을 실행한다.
//
// setns(CLONE_NEWUSER) 는 싱글스레드 프로세스만 호출할 수 있는데 Go 런타임은
// 이미 멀티스레드다 — Stage 1 에서 clone 을 쓸 수밖에 없었던 것과 같은 제약이다.
// 순수 Go 로는 user namespace 에 들어갈 수 없으므로 util-linux 의 nsenter 에
// 위임한다. nsenter 는 싱글스레드 C 프로그램이라 제약을 받지 않는다.
// lxc-attach 가 하는 일과 실질적으로 같다.
//
// 대안이었던 cgo constructor(runc 방식)는 빌드가 복잡해져 채택하지 않았다.
func cmdExec(args []string) error {
	flagArgs, cmdArgs, hasCmd := splitArgs(args)
	name, flagArgs := takeName(flagArgs)

	fs := flag.NewFlagSet("exec", flag.ContinueOnError)
	noTTY := fs.Bool("no-tty", false, "pty 를 붙이지 않는다")
	if err := fs.Parse(flagArgs); err != nil {
		return err
	}
	if name == "" {
		name, _ = takeName(fs.Args())
	}
	if name == "" || !hasCmd || len(cmdArgs) == 0 {
		return errors.New("사용법: gontainer exec <이름> [--no-tty] -- <명령> [인자...]")
	}

	st, err := state.Load(name)
	if err != nil {
		return err
	}
	if !st.Alive() {
		return fmt.Errorf("%s 이(가) 실행 중이 아닙니다", name)
	}

	if _, err := exec.LookPath("nsenter"); err != nil {
		return fmt.Errorf("nsenter 를 찾을 수 없습니다 (util-linux 필요): %w", err)
	}

	// -a 는 대상 프로세스의 모든 namespace 에 들어간다. PID namespace 는 setns
	// 후 fork 해야 적용되는데, nsenter 가 그 처리까지 해준다.
	nsArgs := []string{"-t", fmt.Sprint(st.Pid), "-a", "--"}
	nsArgs = append(nsArgs, cmdArgs...)
	cmd := exec.Command("nsenter", nsArgs...)

	// pty 는 표준 입력이 터미널일 때만 의미가 있다. 파이프로 입력을 주면
	// pty 에는 EOF 를 전달할 방법이 없어(master 를 닫아도 slave 쪽은 열려 있다)
	// 안쪽 셸이 프롬프트에서 영영 기다린다. 터미널이 아니면 그냥 넘겨준다.
	if *noTTY || !console.StdinIsTerminal() {
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				os.Exit(ee.ExitCode())
			}
			return err
		}
		return nil
	}

	// pty 를 붙인다. 대화형 셸이 동작하려면 stdin/stdout 이 터미널이어야 한다.
	pty, err := console.Open()
	if err != nil {
		return err
	}
	defer pty.Close()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = pty.Slave, pty.Slave, pty.Slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}

	// 호스트 터미널을 통로로 만든다. 에코와 줄 편집은 컨테이너 쪽 pty 가 맡는다.
	// 이것을 하지 않으면 같은 입력이 두 번 보인다 — MakeRaw 주석 참고.
	in := int(os.Stdin.Fd())
	restore, err := console.MakeRaw(in)
	if err != nil {
		return fmt.Errorf("터미널 raw 모드 전환: %w", err)
	}
	defer restore()

	_ = pty.SyncWinsize(in)
	// 창 크기가 바뀌면 커널이 SIGWINCH 를 보낸다. 컨테이너 쪽 pty 에도
	// 전달해야 안쪽 셸이 새 폭을 안다.
	winch := make(chan os.Signal, 1)
	signal.Notify(winch, syscall.SIGWINCH)
	defer signal.Stop(winch)
	go func() {
		for range winch {
			_ = pty.SyncWinsize(in)
		}
	}()

	if err := cmd.Start(); err != nil {
		restore()
		return fmt.Errorf("nsenter 실행: %w", err)
	}
	pty.CloseSlave()

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(os.Stdout, pty.Master)
	}()
	go func() { _, _ = io.Copy(pty.Master, os.Stdin) }()

	waitErr := cmd.Wait()
	_ = pty.Master.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	<-done

	if waitErr != nil {
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			// os.Exit 은 defer 를 건너뛴다. 터미널을 raw 인 채로 두면 셸로
			// 돌아왔을 때 입력이 보이지 않는다.
			restore()
			os.Exit(ee.ExitCode())
		}
		return waitErr
	}
	return nil
}
