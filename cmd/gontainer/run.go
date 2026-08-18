package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"github.com/baro/gontainer/internal/containerinit"
	"github.com/baro/gontainer/internal/idmap"
	"github.com/baro/gontainer/internal/image"
	"github.com/baro/gontainer/internal/mountns"
)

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
	// ExtraFiles 의 슬라이스 순서가 곧 자식의 fd 번호다 (3 부터).
	// internal/containerinit 의 syncFD / rootfsFD 상수와 반드시 짝을 맞춰야 한다.
	child.ExtraFiles = []*os.File{syncR} // fd 3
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
		Cloneflags: syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS |
			syscall.CLONE_NEWPID | syscall.CLONE_NEWNET,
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
	child.Env = os.Environ()
	if *quiet {
		child.Env = append(child.Env, containerinit.EnvQuiet+"=1")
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

		child.ExtraFiles = append(child.ExtraFiles, mnt) // fd 4
	}

	if err := child.Start(); err != nil {
		return fmt.Errorf("자식 프로세스 생성: %w", err)
	}
	pid := child.Process.Pid
	trace("자식 생성됨 (호스트 기준 pid=%d)", pid)
	trace("user namespace 매핑 = %q (컨테이너 0..%d <-> 호스트 %d..%d)",
		idmap.Default.String(), idmap.Default.Size-1,
		idmap.Default.HostID, idmap.Default.HostID+idmap.Default.Size-1)

	// 자식은 지금 동기화 파이프에서 대기 중이다. 매핑은 이미 Go 런타임이
	// 처리했으므로, 이 구간은 이후 단계에서 veth 이동 같은 부모 쪽 준비 작업이
	// 들어갈 자리다.

	// 자식 재개.
	if _, err := syncW.Write([]byte{1}); err != nil {
		_ = child.Process.Kill()
		_, _ = child.Process.Wait()
		return fmt.Errorf("자식에게 진행 신호 전송: %w", err)
	}
	trace("진행 신호 전송, 자식의 exec 대기")

	if err := child.Wait(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			os.Exit(ee.ExitCode())
		}
		return fmt.Errorf("자식 대기: %w", err)
	}
	return nil
}
