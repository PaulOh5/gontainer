package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/baro/gontainer/internal/container"
	"github.com/baro/gontainer/internal/state"
)

// defaultImage 는 --rootfs 를 주지 않았을 때 쓸 이미지다.
const defaultImage = "/var/lib/gontainer/images/ubuntu-24.04/rootfs"

// SuperviseSubcommand 는 백그라운드 관리 프로세스로 실행될 때의 숨은 argv[1] 이다.
const SuperviseSubcommand = "__supervise"

// splitArgs 는 "--" 를 기준으로 인자를 나눈다.
//
// flag 패키지가 "--" 를 소비해버려서 그것이 있었는지 알 수 없기 때문에 직접
// 자른다. 그 구분이 동작을 가른다.
//
//	gontainer run web            -> 이미지의 init 을 백그라운드로 부팅 (system container)
//	gontainer run web -- /bin/sh -> 그 명령을 PID 1 로 포그라운드 실행 (일회성)
func splitArgs(args []string) (before, after []string, hasSep bool) {
	for i, a := range args {
		if a == "--" {
			return args[:i], args[i+1:], true
		}
	}
	return args, nil, false
}

// takeName 은 인자 앞쪽의 위치 인자(컨테이너 이름)를 떼어낸다.
//
// Go 의 flag 패키지는 첫 비플래그 인자에서 파싱을 멈춘다. 그래서
// "exec web --no-tty" 처럼 이름이 앞에 오면 --no-tty 까지 위치 인자로 취급된다.
// 사람에게 자연스러운 순서는 이름이 앞이므로, 파싱 전에 직접 떼어낸다.
func takeName(args []string) (name string, rest []string) {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return args[0], args[1:]
	}
	return "", args
}

func cmdRun(args []string) error {
	flagArgs, cmdArgs, hasCmd := splitArgs(args)
	posName, flagArgs := takeName(flagArgs)

	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, `사용법:
  gontainer run [옵션] <이름>              이미지의 init 을 백그라운드로 부팅
  gontainer run [옵션] [<이름>] -- <명령>  명령을 PID 1 로 포그라운드 실행

옵션:
`)
		fs.PrintDefaults()
	}
	quiet := fs.Bool("quiet", false, "단계별 관찰 로그를 끈다")
	rootfs := fs.String("rootfs", "", "컨테이너 루트 (비우면 기본 이미지, 명령 실행 시에는 호스트 루트)")
	nameFlag := fs.String("name", "", "컨테이너 이름 (위치 인자로도 줄 수 있다)")
	memory := fs.String("memory", "", "메모리 상한 (예: 512M, 1G)")
	pids := fs.String("pids", "", "프로세스 수 상한 (예: 100)")
	cpuLimit := fs.String("cpu", "", "CPU 상한 (예: 50%, 1.5)")
	hostname := fs.String("hostname", "", "컨테이너 hostname (비우면 컨테이너 이름)")
	noOverlay := fs.Bool("no-overlay", false,
		"overlay 없이 이미지에 직접 마운트한다. 컨테이너의 쓰기가 이미지에 그대로 남는다\n"+
			"\t(Stage 8 까지의 동작. 비교 학습용)")
	noNet := fs.Bool("no-net", false, "네트워크를 붙이지 않는다 (격리된 빈 netns)")
	noConsole := fs.Bool("no-console", false, "컨테이너에 pty 콘솔을 붙이지 않는다")
	stopTimeout := fs.Duration("stop-timeout", container.DefaultStopTimeout,
		"종료 시그널을 보낸 뒤 SIGKILL 로 승격하기까지의 유예")
	foreground := fs.Bool("foreground", false, "백그라운드 부팅 대신 포그라운드로 붙어 있는다")
	useInit := fs.Bool("init", false,
		"컨테이너의 PID 1 을 gontainer 가 맡는다. 좀비를 수거하고 시그널을 전달한다.\n"+
			"\t끄면 지정한 명령이 그대로 PID 1 이 되며, PID 1 의 의무는 그 프로그램 책임이 된다.")
	if err := fs.Parse(flagArgs); err != nil {
		return err
	}

	name := *nameFlag
	if posName != "" {
		name = posName
	} else if positional := fs.Args(); len(positional) > 0 {
		name = positional[0]
	}
	if name == "" {
		name = fmt.Sprintf("run-%d", os.Getpid())
	}
	if strings.ContainsAny(name, "/ \t") {
		return fmt.Errorf("컨테이너 이름에 쓸 수 없는 문자가 있습니다: %q", name)
	}

	spec := &container.Spec{
		Name: name, Rootfs: *rootfs, Command: cmdArgs,
		Hostname: *hostname, Memory: *memory, Pids: *pids, CPU: *cpuLimit,
		NoOverlay: *noOverlay,
		NoNet:     *noNet, NoConsole: *noConsole, UseInit: *useInit,
		Quiet: *quiet, StopTimeout: *stopTimeout,
	}

	// 명령을 준 경우는 일회성 실행이다. rootfs 를 지정하지 않았으면 호스트
	// 루트를 그대로 쓴다 — Stage 1 부터 이어온 동작이며 검증 스크립트가 쓴다.
	//
	// 명령이 없으면 system container 다. 이미지의 init 을 띄우므로 rootfs 가
	// 반드시 필요하고, 백그라운드로 돌아야 exec/stop 이 의미를 갖는다.
	if !hasCmd {
		if spec.Rootfs == "" {
			spec.Rootfs = defaultImage
		}
		if !*foreground {
			return startBackground(spec)
		}
	}
	return runForeground(spec)
}

// runForeground 는 컨테이너를 포그라운드로 띄우고 종료 코드를 물려받는다.
func runForeground(spec *container.Spec) error {
	res, err := container.Run(spec, nil)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		os.Exit(res.ExitCode)
	}
	return nil
}

// startBackground 는 관리 프로세스를 띄우고 즉시 돌아온다.
//
// 컨테이너가 이 프로세스보다 오래 살아야 하므로, 컨테이너를 붙잡고 있을 다른
// 프로세스가 필요하다. 자기 자신을 __supervise 로 다시 실행해 그 역할을 맡긴다.
// Docker 의 containerd-shim, LXC 의 monitor 와 같은 자리다.
func startBackground(spec *container.Spec) error {
	if old, err := state.Load(spec.Name); err == nil && old.Alive() {
		return fmt.Errorf("%s 은(는) 이미 실행 중입니다 (pid %d)", spec.Name, old.Pid)
	}
	// 죽은 컨테이너의 흔적은 치우고 시작한다.
	_ = state.Remove(spec.Name)

	if err := os.MkdirAll(state.Dir(spec.Name), 0o755); err != nil {
		return fmt.Errorf("상태 디렉터리: %w", err)
	}
	cfgPath := filepath.Join(state.Dir(spec.Name), "spec.json")
	b, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return fmt.Errorf("spec 직렬화: %w", err)
	}
	if err := os.WriteFile(cfgPath, b, 0o644); err != nil {
		return fmt.Errorf("spec 기록: %w", err)
	}

	logPath := filepath.Join(state.Dir(spec.Name), "console.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("로그 파일: %w", err)
	}
	defer logFile.Close()

	sup := exec.Command("/proc/self/exe", SuperviseSubcommand, spec.Name)
	sup.Stdin = nil
	sup.Stdout, sup.Stderr = logFile, logFile
	// Setsid 로 새 세션을 만들어 터미널과의 연결을 끊는다. 이것이 없으면
	// 호출한 셸이 종료될 때 SIGHUP 을 함께 받는다.
	sup.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := sup.Start(); err != nil {
		return fmt.Errorf("관리 프로세스 생성: %w", err)
	}
	// 관리 프로세스는 우리보다 오래 산다. Wait 하지 않고 놓아준다.
	_ = sup.Process.Release()

	// 상태 파일이 생기기를 기다린다. 그것이 곧 "컨테이너가 떴다" 는 신호다.
	st, err := waitForState(spec.Name, 15*time.Second, logPath)
	if err != nil {
		return err
	}
	fmt.Printf("%s 시작됨 (pid %d", st.Name, st.Pid)
	if st.IP != "" {
		fmt.Printf(", %s", st.IP)
	}
	fmt.Printf(")\n")
	return nil
}

// waitForState 는 관리 프로세스가 상태를 기록할 때까지 기다린다.
func waitForState(name string, timeout time.Duration, logPath string) (*state.State, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if st, err := state.Load(name); err == nil {
			return st, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	// 실패했다면 이유가 로그에 있다. 그대로 보여준다.
	tail, _ := os.ReadFile(logPath)
	msg := strings.TrimSpace(string(tail))
	if msg == "" {
		msg = "(로그 없음)"
	}
	return nil, fmt.Errorf("%s 시작 실패:\n%s", name, msg)
}

// cmdSupervise 는 백그라운드 관리 프로세스의 본체다.
//
// 컨테이너가 끝날 때까지 붙어 있으면서 콘솔 출력을 로그로 받고, 상태 파일을
// 만들고 지운다. 이 프로세스가 죽으면 컨테이너도 함께 정리된다.
func cmdSupervise(args []string) error {
	if len(args) != 1 {
		return errors.New("사용법: gontainer " + SuperviseSubcommand + " <이름>")
	}
	name := args[0]

	b, err := os.ReadFile(filepath.Join(state.Dir(name), "spec.json"))
	if err != nil {
		return fmt.Errorf("spec 읽기: %w", err)
	}
	var spec container.Spec
	if err := json.Unmarshal(b, &spec); err != nil {
		return fmt.Errorf("spec 해석: %w", err)
	}

	// 콘솔 출력은 우리 stdout 으로 흘려보낸다. startBackground 가 그것을
	// console.log 로 향하게 해두었다.
	spec.ConsoleOut = os.Stdout
	logPath := filepath.Join(state.Dir(name), "console.log")

	res, err := container.Run(&spec, func(st *state.State) error {
		st.LogPath = logPath
		st.SupervisorPid = os.Getpid()
		return state.Save(st)
	})
	// 상태 파일은 지우지 않는다.
	//
	// 지우면 정지된 컨테이너가 목록에서 통째로 사라져, 왜 죽었는지 확인할 길이
	// 없어진다. State.Alive 가 pid namespace inode 로 생사를 판별하므로 파일이
	// 남아 있어도 STOPPED 로 정확히 표시된다. 흔적은 delete 가 지운다.
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		fmt.Fprintf(os.Stderr, "컨테이너 종료 코드 %d\n", res.ExitCode)
	}
	return nil
}
