package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/baro/gontainer/internal/cgroup"
	"github.com/baro/gontainer/internal/console"
	"github.com/baro/gontainer/internal/containerinit"
	"github.com/baro/gontainer/internal/idmap"
	"github.com/baro/gontainer/internal/image"
	"github.com/baro/gontainer/internal/mountns"
	"github.com/baro/gontainer/internal/network"
)

// defaultStopTimeout 은 종료 시그널 전달 후 SIGKILL 로 승격하기까지의 유예다.
//
// Stage 4 에서는 3초 고정이었다. 그때는 PID 1 이 sleep 같은 단일 프로세스라
// 3초면 충분했다. system container 는 다르다 — systemd 가 서비스 수십 개를
// 순서대로 정지시켜야 하고, 부팅 직후일수록 오래 걸린다(실측: 부팅 3초 시점에
// 종료가 3.6초, 15초 시점에는 0.7초).
//
// Docker 의 기본값과 같은 10초로 잡는다. systemd 자신의
// DefaultTimeoutStopSec 는 90초이므로 이보다도 짧다.
const defaultStopTimeout = 10 * time.Second

// consoleDrainTimeout 은 컨테이너 종료 후 pty 에 남은 출력을 기다리는 시간이다.
const consoleDrainTimeout = 300 * time.Millisecond

// sigPowerOff 는 systemd 에게 정상 종료를 요청하는 시그널이다.
//
// systemd 는 PID 1 일 때 SIGTERM 을 무시한다 — 시스템 관리자가 종료 요청으로
// 받아들일 시그널을 따로 정해두었기 때문이다. 문서상 SIGRTMIN+3 이 poweroff,
// +4 가 halt, +5 가 reboot 다.
//
// SIGRTMIN 의 실제 번호는 libc 가 정한다. glibc 는 32, 33 을 스레드 구현에
// 예약하고 34 부터 내주므로 SIGRTMIN+3 은 37 이다. Go 의 syscall 패키지에는
// 실시간 시그널 상수가 없어 직접 계산한다.
const (
	sigRTMin    = 34
	sigPowerOff = syscall.Signal(sigRTMin + 3)
)

// isSystemdTarget 은 실행할 명령이 systemd 인지 어림한다.
// 종료 시그널을 무엇으로 보낼지 결정하는 데 쓴다.
func isSystemdTarget(cmd string) bool {
	base := filepath.Base(cmd)
	return base == "systemd" || base == "init"
}

// cmdRun 은 부모(호스트) 컨텍스트다.
//
// Stage 1 범위: user namespace 하나만 만들고 uid/gid 매핑을 넣는다.
// rootfs 전환, cgroup, 네트워크는 다음 단계에서 붙는다.
func cmdRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, "사용법: gontainer run [옵션] -- <명령> [인자...]\n\n옵션:\n")
		fs.PrintDefaults()
	}
	quiet := fs.Bool("quiet", false, "단계별 관찰 로그를 끈다")
	rootfs := fs.String("rootfs", "", "컨테이너 루트로 쓸 디렉터리 (비우면 호스트 루트를 그대로 쓴다)")
	name := fs.String("name", "", "컨테이너 이름 (cgroup 경로에 쓰인다. 비우면 자동 생성)")
	memory := fs.String("memory", "", "메모리 상한 (예: 512M, 1G)")
	pids := fs.String("pids", "", "프로세스 수 상한 (예: 100)")
	cpuLimit := fs.String("cpu", "", "CPU 상한 (예: 50%, 1.5)")
	hostname := fs.String("hostname", "", "컨테이너 hostname (비우면 컨테이너 이름을 쓴다)")
	noNet := fs.Bool("no-net", false, "네트워크를 붙이지 않는다 (격리된 빈 netns)")
	noConsole := fs.Bool("no-console", false, "컨테이너에 pty 콘솔을 붙이지 않는다")
	stopTimeout := fs.Duration("stop-timeout", defaultStopTimeout,
		"종료 시그널을 보낸 뒤 SIGKILL 로 승격하기까지의 유예")
	useInit := fs.Bool("init", false,
		"컨테이너의 PID 1 을 gontainer 가 맡는다. 좀비를 수거하고 시그널을 전달한다.\n"+
			"\t끄면 지정한 명령이 그대로 PID 1 이 되며, PID 1 의 의무는 그 프로그램 책임이 된다.")
	if err := fs.Parse(args); err != nil {
		return err
	}

	target := fs.Args()
	if len(target) == 0 {
		target = []string{"/bin/sh"}
	}

	if os.Geteuid() != 0 {
		return errors.New("root 로 실행해야 합니다 (sudo). 설계문서 3.1 참고")
	}

	trace := func(format string, a ...any) {
		if !*quiet {
			fmt.Fprintf(os.Stderr, "[부모] "+format+"\n", a...)
		}
	}

	// cgroup 은 clone 전에 준비되어야 한다. CLONE_INTO_CGROUP 이 자식을
	// 만들면서 곧바로 그 안에 넣기 때문이다.
	limits := cgroup.Limits{Memory: *memory, Pids: *pids, CPU: *cpuLimit}
	cgName := *name
	if cgName == "" {
		cgName = fmt.Sprintf("run-%d", os.Getpid())
	}
	cg, err := cgroup.Create(cgName, limits)
	if err != nil {
		return err
	}
	// 정리를 한 곳에 모은다.
	//
	// os.Exit 은 defer 를 실행하지 않는다. 자식의 종료 코드를 그대로 물려주려면
	// os.Exit 을 써야 하므로, 정리를 defer 에만 맡기면 그 경로에서 자원이 샌다.
	// Stage 4 에서 cgroup 하나만 놓고 개별 대응했다가 Stage 6 에서 네트워크가
	// 추가되며 같은 함정에 다시 빠졌다. 등록해두고 두 경로 모두에서 부르되,
	// sync.Once 로 중복 실행을 막는다.
	var cleanupOnce sync.Once
	cleanups := []func() error{cg.Remove}
	cleanup := func() {
		cleanupOnce.Do(func() {
			// 등록의 역순으로 해제한다.
			for i := len(cleanups) - 1; i >= 0; i-- {
				if err := cleanups[i](); err != nil {
					fmt.Fprintf(os.Stderr, "경고: %v\n", err)
				}
			}
		})
	}
	defer cleanup()
	if limits.IsZero() {
		trace("cgroup %s 생성 (제한 없음)", cg.Path)
	} else {
		trace("cgroup %s 생성 — memory=%q pids=%q cpu=%q",
			cg.Path, *memory, *pids, *cpuLimit)
	}

	// cgroup 을 컨테이너에게 위임한다. 마운트만 해서는 읽기만 가능하다 —
	// cgroup 디렉터리가 호스트 root 소유이기 때문이다. Stage 7 의 systemd 는
	// 서비스마다 하위 cgroup 을 만들어야 해서 쓰기 권한이 필수다.
	//
	// Stage 3 의 파일 소유권 문제와 같은 상황이지만 여기서는 idmapped mount 를
	// 쓸 수 없다. cgroupfs 는 idmapped mount 를 지원하지 않으므로 chown 한다.
	if err := cg.Delegate(int(idmap.Default.HostID), int(idmap.Default.HostID)); err != nil {
		return err
	}
	trace("cgroup 을 uid %d 에게 위임", idmap.Default.HostID)

	// 네트워크 준비. veth 쌍을 만들어 한쪽을 브리지에 붙여둔다.
	// 나머지 한쪽을 컨테이너 netns 로 옮기는 것은 자식이 생긴 뒤에야 가능하다.
	var netCfg *network.Config
	var resolvConf string
	if !*noNet {
		netCfg, err = network.Setup(cgName)
		if err != nil {
			return err
		}
		cleanups = append(cleanups, func() error { return network.Teardown(netCfg) })
		trace("네트워크 준비 — %s (브리지 %s, veth %s)",
			netCfg.CIDR(), network.BridgeName, netCfg.HostVeth)

		// DNS. 이미지 안의 /etc/resolv.conf 를 고치지 않고 컨테이너별 파일을
		// 만들어 자식이 bind mount 로 덮어씌운다.
		rc, err := network.WriteResolvConf(filepath.Join("/var/lib/gontainer", cgName), trace)
		if err != nil {
			return err
		}
		resolvConf = rc
		trace("resolv.conf 생성 — %s", rc)
	}

	// 부모 -> 자식 동기화 파이프.
	//
	// 자식은 clone 직후 곧바로 깨어나지만 그 시점엔 아직 매핑이 없어서 uid 가
	// 65534(nobody) 다. 이 상태로 exec 해버리면 영영 nobody 로 굳는다.
	// 그래서 자식은 이 파이프에서 1바이트를 읽을 때까지 멈춰 있는다.
	// sleep 은 경합이고, 시그널은 자식이 핸들러를 걸기 전에 도착할 수 있다.
	// 파이프는 read(2) 가 자연스럽게 블록되고, 부모가 죽으면 EOF 로 구분된다.
	syncR, syncW, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("동기화 파이프 생성: %w", err)
	}
	defer syncR.Close()
	defer syncW.Close()

	// 자기 자신을 컨테이너의 첫 프로세스로 re-exec 한다.
	// Go 런타임은 이미 멀티스레드라 unshare(CLONE_NEWUSER) 를 쓸 수 없다.
	// clone(2) 은 fork 와 exec 사이의 싱글스레드 구간에서 일어나므로 안전하다.
	child := exec.Command("/proc/self/exe", append([]string{containerinit.Subcommand}, target...)...)
	child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
	child.Env = os.Environ()
	// ExtraFiles[i] 는 자식에서 fd 3+i 가 된다. 옵션에 따라 넘기는 것이 달라져
	// 번호가 고정되지 않으므로, 순서에 의존하는 대신 실제 번호를 환경변수로
	// 알려준다. 슬라이스 순서를 바꿔도 자식이 엉뚱한 fd 를 읽지 않는다.
	child.ExtraFiles = []*os.File{syncR} // fd 3 = 동기화 파이프 (고정)
	passFD := func(f *os.File, env string) {
		child.ExtraFiles = append(child.ExtraFiles, f)
		fd := 2 + len(child.ExtraFiles) // 0,1,2 다음부터
		child.Env = append(child.Env, fmt.Sprintf("%s=%d", env, fd))
	}
	// 매핑과 자격 전환은 반드시 clone(2) 과 exec(2) 사이에서 일어나야 한다.
	//
	// 이유가 두 겹이다.
	//   1. 매핑 전의 자식은 호스트 uid 0 이 매핑 범위(100000..165535) 밖이라
	//      overflowuid(65534, nobody) 로 보인다.
	//   2. uid != 0 인 프로세스가 exec 하면 capability 가 전부 떨어진다. clone 된
	//      자식은 새 user namespace 에서 전체 capability 를 받지만, 매핑되기 전에
	//      exec 이 일어나면 그 자리에서 다 잃는다.
	//
	// 그런데 clone 과 exec 사이는 사용자 코드가 도달할 수 없는 구간이다.
	// Go 런타임만 거기에 끼어들 수 있고, 그래서 이 필드들이 존재한다.
	// 런타임은 clone -> (부모가 매핑 기록) -> setgroups/setgid/setuid -> exec
	// 순서로 처리한다.
	child.SysProcAttr = &syscall.SysProcAttr{
		// CLONE_NEWNS 를 Cloneflags 로 넣으면 Go 는 / 를 MS_PRIVATE 로 만들어주지
		// 않는다 (Unshareflags 경로에서만 해준다). 전파 차단은 자식이 직접 한다.
		// internal/mountns.MakeRootPrivate 참고.
		//
		// PID/NET namespace 가 여기 있는 것은 커널이 강제하기 때문이다. user
		// namespace 안에서 procfs 를 마운트하려면 pid namespace 를 소유한
		// user namespace 에서 CAP_SYS_ADMIN 이 있어야 하고, sysfs 는 net
		// namespace 에 대해 같은 조건을 요구한다. 새 user namespace 는 자기와
		// 함께 만들어진 namespace 만 소유하므로, 같은 clone 호출에 넣지 않으면
		// /proc 도 /sys 도 EPERM 이다 (실측 확인).
		//
		// 결과로 자식은 새 pid namespace 의 PID 1 이 된다. 좀비 수거와 시그널
		// 처리 같은 PID 1 의 의무는 아직 구현되지 않았다 (Stage 5).
		// uts  : hostname
		// ipc  : System V IPC, POSIX 메시지 큐
		// cgroup: 컨테이너가 자기 cgroup 을 / 로 보게 한다. 켜지 않으면
		//         /proc/self/cgroup 에 호스트 경로가 그대로 노출된다.
		Cloneflags: syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS |
			syscall.CLONE_NEWPID | syscall.CLONE_NEWNET |
			syscall.CLONE_NEWUTS | syscall.CLONE_NEWIPC |
			syscall.CLONE_NEWCGROUP,

		// 자식을 만들면서 곧바로 이 cgroup 안에 넣는다 (clone3 의
		// CLONE_INTO_CGROUP). 전통적인 방식은 프로세스를 만든 뒤 pid 를
		// cgroup.procs 에 써서 옮기는 것인데, 그 사이에 자식이 제한 없이 도는
		// 창이 생긴다. 여기서는 태어나는 순간부터 제한 안에 있다.
		UseCgroupFD: true,
		CgroupFD:    cg.FD(),
		UidMappings: []syscall.SysProcIDMap{idmap.Default.SysProcIDMap()},
		GidMappings: []syscall.SysProcIDMap{idmap.Default.SysProcIDMap()},

		// setgroups 를 살려둔다. root 로 실행하므로 커널이 deny 를 요구하지 않고,
		// Stage 7 의 systemd 가 보조 그룹을 다룰 수 있어야 한다.
		// (기본값 false 는 /proc/<pid>/setgroups 에 "deny" 를 쓴다.)
		GidMappingsEnableSetgroups: true,

		// 새 user namespace 안에서의 uid/gid 0 으로 전환한다.
		// 호스트에서 보면 100000 이다. 이 전환 시점에는 아직 exec 전이라
		// capability 가 살아 있어서 setuid 가 허용된다.
		Credential: &syscall.Credential{Uid: 0, Gid: 0},
	}
	if *quiet {
		child.Env = append(child.Env, containerinit.EnvQuiet+"=1")
	}
	hn := *hostname
	if hn == "" {
		hn = cgName
	}
	child.Env = append(child.Env, containerinit.EnvHostname+"="+hn)

	// systemd 는 이 변수로 컨테이너 안임을 판단한다. 없으면 실기기로 오인해
	// 하드웨어 관련 유닛을 띄우려 든다. 값은 런타임 이름이며, systemd 가 모르는
	// 값이면 "container-other" 로 취급한다 — 컨테이너로 인식되는 데는 충분하다.
	child.Env = append(child.Env, "container=gontainer")
	if *useInit {
		child.Env = append(child.Env, containerinit.EnvInit+"=1")
	}
	if resolvConf != "" {
		child.Env = append(child.Env, containerinit.EnvResolvConf+"="+resolvConf)
	}
	if *rootfs != "" {
		abs, err := filepath.Abs(*rootfs)
		if err != nil {
			return fmt.Errorf("rootfs 경로 해석: %w", err)
		}
		if err := image.Prepare(abs); err != nil {
			return err
		}
		child.Env = append(child.Env, containerinit.EnvRootfs+"="+abs)

		// idmapped mount 는 부모만 만들 수 있다. rootfs 가 놓인 ext4 는 호스트
		// root 가 initial user namespace 에서 마운트한 것이라, 자식(새 userns)
		// 에서는 mount_setattr 이 EPERM 이다.
		//
		// 매핑을 담을 user namespace 가 필요한데 컨테이너의 것은 아직 없다.
		// 같은 매핑을 가진 껍데기 namespace 를 따로 만들어 쓴다.
		holder, err := idmap.NewHolder(idmap.Default, idmap.Default)
		if err != nil {
			return err
		}
		defer holder.Close()
		trace("idmap holder 생성, user namespace fd 확보")

		mnt, err := mountns.NewIdmappedMount(abs, holder.NSFd())
		if err != nil {
			return err
		}
		defer mnt.Close()
		trace("idmapped mount 준비 완료 (아직 트리에 걸리지 않음)")

		passFD(mnt, containerinit.EnvRootfsFD)
	}

	// 콘솔용 pty. slave 를 자식에게 넘겨 /dev/console 로 연결하게 하고,
	// 부모는 master 를 읽어 자기 출력으로 흘려보낸다.
	var pty *console.PTY
	if !*noConsole {
		pty, err = console.Open()
		if err != nil {
			return err
		}
		defer pty.Close()
		if err := pty.Chown(int(idmap.Default.HostID), int(idmap.Default.HostID)); err != nil {
			return err
		}
		child.Env = append(child.Env, containerinit.EnvConsole+"="+pty.SlavePath)
		trace("콘솔 pty 준비 완료 — %s (uid %d 소유)", pty.SlavePath, idmap.Default.HostID)
	}

	if err := child.Start(); err != nil {
		return fmt.Errorf("자식 프로세스 생성: %w", err)
	}
	pid := child.Process.Pid
	trace("자식 생성됨 (호스트 기준 pid=%d)", pid)

	consoleDone := make(chan struct{})
	if pty != nil {
		// 부모의 slave 를 여기서 닫으면 안 된다.
		//
		// 자식은 pivot_root 직전에야 slave 를 bind mount 하고, 그 전까지는 아무도
		// slave 를 열고 있지 않다. slave 를 연 프로세스가 0 이 되는 순간 master
		// 읽기가 EIO 로 끝나므로, 여기서 닫으면 복사 goroutine 이 곧바로 죽고
		// 이후의 콘솔 출력이 통째로 사라진다.
		//
		// 컨테이너가 끝난 뒤 drainConsole 에서 닫는다.
		go func() {
			defer close(consoleDone)
			// 컨테이너가 콘솔에 쓴 것을 그대로 흘려보낸다. 컨테이너가 끝나면
			// master 읽기가 EIO 로 끝나므로 오류는 무시한다.
			_, _ = io.Copy(os.Stdout, pty.Master)
		}()
	} else {
		close(consoleDone)
	}

	// drainConsole 은 컨테이너가 끝난 뒤 pty 에 남은 출력을 마저 흘려보낸다.
	//
	// 자식이 죽었다고 해서 pty 버퍼가 빈 것은 아니다. 그대로 종료하면 마지막
	// 메시지가 사라지는데, 하필 그 마지막 메시지가 실패 원인인 경우가 많다.
	// 읽기 마감을 걸어 복사 goroutine 이 스스로 끝나게 한 뒤 기다린다.
	drainConsole := func() {
		if pty == nil {
			return
		}
		// 부모 쪽 slave 를 닫아 컨테이너가 남긴 출력만 남게 한다.
		pty.CloseSlave()
		// 읽기 마감을 걸어 복사 goroutine 이 스스로 끝나게 한다.
		_ = pty.Master.SetReadDeadline(time.Now().Add(consoleDrainTimeout))
		<-consoleDone
	}

	// 자식이 끝났음을 알리는 채널. 시그널 승격 타이머가 이걸 본다.
	childDone := make(chan struct{})

	// 부모가 SIGINT/SIGTERM 으로 죽으면 defer 가 실행되지 않아 cgroup 이 샌다.
	// 시그널을 가로채 자식에게 전달하면, 자식이 죽으면서 Wait 이 반환되고
	// 정상 종료 경로를 그대로 탄다.
	//
	// 이것은 부모(호스트 쪽 관리자) 의 시그널 처리다. 컨테이너 PID 1 의 시그널
	// 처리는 별개의 문제이며 아직 구현되지 않았다 (Stage 5).
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	// systemd 는 SIGTERM 을 무시하므로 종료 요청을 자기 규약대로 바꿔 보낸다.
	stopSignal := func(sig os.Signal) os.Signal { return sig }
	if isSystemdTarget(target[0]) {
		stopSignal = func(sig os.Signal) os.Signal {
			if sig == syscall.SIGTERM || sig == syscall.SIGINT {
				return sigPowerOff
			}
			return sig
		}
		trace("종료 시그널로 SIGRTMIN+3(%d) 을 쓴다 (systemd poweroff 규약)", int(sigPowerOff))
	}

	go func() {
		for sig := range sigCh {
			out := stopSignal(sig)
			trace("시그널 %v 수신 — 컨테이너에 %v 전달", sig, out)
			_ = child.Process.Signal(out)

			// 전달만으로는 끝나지 않을 수 있다. 커널은 pid namespace 의 init 에
			// SIGNAL_UNKILLABLE 을 걸어서, 핸들러를 등록하지 않은 시그널은
			// 조상 namespace 에서 보내도 무시한다. SIGKILL 만 예외다.
			//
			// 지금 컨테이너의 PID 1 은 시그널 핸들러가 없으므로 SIGTERM 을
			// 그냥 무시하고, 부모는 영원히 기다리게 된다. 유예 시간을 준 뒤
			// SIGKILL 로 승격한다.
			//
			// Stage 5 에서 PID 1 이 제대로 시그널을 다루게 되면 이 승격은
			// 예외 경로가 되고, 정상 경로는 위의 전달만으로 끝난다.
			go func() {
				timer := time.NewTimer(*stopTimeout)
				defer timer.Stop()
				select {
				case <-childDone:
				case <-timer.C:
					trace("%v 안에 종료하지 않음 — SIGKILL 로 승격", *stopTimeout)
					_ = child.Process.Kill()
				}
			}()
		}
	}()
	trace("user namespace 매핑 = %q (컨테이너 0..%d <-> 호스트 %d..%d)",
		idmap.Default.String(), idmap.Default.Size-1,
		idmap.Default.HostID, idmap.Default.HostID+idmap.Default.Size-1)

	// 자식은 지금 동기화 파이프에서 대기 중이다. 매핑은 Go 런타임이 이미
	// 처리했고, 이 구간이 부모만 할 수 있는 준비 작업의 자리다.
	//
	// veth 를 netns 로 옮기는 일이 여기 있어야 하는 이유: 옮기려면 대상
	// namespace 를 가리킬 pid 가 필요하므로 자식이 존재해야 하고, 자식이
	// 네트워크를 쓰기 전에는 끝나 있어야 한다. 동기화 파이프가 그 사이를
	// 벌려준다.
	if netCfg != nil {
		if err := network.Attach(netCfg, pid); err != nil {
			_ = child.Process.Kill()
			_, _ = child.Process.Wait()
			return err
		}
		trace("veth 를 netns 로 이동하고 설정 완료 — %s, 기본 경로 %s",
			netCfg.CIDR(), network.GatewayIP)
	}

	// 자식 재개.
	if _, err := syncW.Write([]byte{1}); err != nil {
		_ = child.Process.Kill()
		_, _ = child.Process.Wait()
		return fmt.Errorf("자식에게 진행 신호 전송: %w", err)
	}
	trace("진행 신호 전송, 자식의 exec 대기")

	waitErr := child.Wait()
	close(childDone)
	drainConsole()

	// 종료 후 cgroup 통계를 읽는다. memory.events 는 프로세스가 죽은 뒤에도
	// 남아 있어서 OOM 으로 죽었는지 사후에 확인할 수 있다.
	if n := cg.OOMKills(); n > 0 {
		trace("cgroup 통계: OOM kill %d 회 (메모리 상한 초과)", n)
	}
	if peak := cg.MemoryPeak(); peak > 0 {
		trace("cgroup 통계: 최대 메모리 사용 %s", humanBytes(peak))
	}

	if waitErr != nil {
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			code := exitCode(ee, trace)
			cleanup() // os.Exit 은 defer 를 실행하지 않는다
			os.Exit(code)
		}
		return fmt.Errorf("자식 대기: %w", waitErr)
	}
	return nil
}

// exitCode 는 자식의 종료 상태를 셸 관례에 맞는 코드로 바꾼다.
//
// ExitError.ExitCode 는 시그널로 죽은 프로세스에 대해 -1 을 돌려준다.
// 그대로 os.Exit 에 넘기면 255 가 되어 원인이 사라진다. 셸과 마찬가지로
// 128+시그널번호로 보고하면 호출자가 SIGKILL(137) 인지 SIGTERM(143) 인지
// 구분할 수 있다. OOM kill 은 SIGKILL 이므로 137 이 된다.
func exitCode(ee *exec.ExitError, trace func(string, ...any)) int {
	if code := ee.ExitCode(); code >= 0 {
		return code
	}
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		sig := ws.Signal()
		trace("컨테이너가 시그널 %d (%s) 로 종료됨", int(sig), sig)
		return 128 + int(sig)
	}
	return 255
}

// humanBytes 는 바이트 수를 읽기 쉬운 형태로 바꾼다.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGT"[exp])
}
