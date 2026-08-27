package mountns

import (
	"fmt"
	"os"
	"syscall"
)

// runtimeMounts 는 컨테이너가 정상적으로 동작하려면 있어야 하는 마운트들이다.
//
// 이미지가 제공하는 정적인 파일들과 달리, 이것들은 실행 중에만 존재해야 하는
// 것들이다. 이미지에 있는 내용을 그대로 쓰면 이전 실행의 흔적(PID 파일, 소켓,
// 락)을 물려받는다. 특히 systemd 는 /run 이 쓰기 가능한 tmpfs 임을 전제한다.
var runtimeMounts = []APIMount{
	{
		Source: "tmpfs", Target: "/run", FSType: "tmpfs",
		Flags: syscall.MS_NOSUID | syscall.MS_NODEV,
		Data:  "mode=755",
		Why:   "systemd 가 소켓과 상태 파일을 두는 곳. 쓰기 가능한 tmpfs 여야 한다",
	},
	{
		Source: "tmpfs", Target: "/run/lock", FSType: "tmpfs",
		Flags: syscall.MS_NOSUID | syscall.MS_NODEV | syscall.MS_NOEXEC,
		Data:  "mode=1777,size=5m",
		Why:   "락 파일. /run 위에 올라가므로 /run 보다 나중이어야 한다",
	},
	{
		Source: "tmpfs", Target: "/dev/shm", FSType: "tmpfs",
		Flags: syscall.MS_NOSUID | syscall.MS_NODEV,
		Data:  "mode=1777",
		Why:   "POSIX 공유 메모리",
	},
	{
		Source: "devpts", Target: "/dev/pts", FSType: "devpts",
		Flags: syscall.MS_NOSUID | syscall.MS_NOEXEC,
		// newinstance 는 이 컨테이너만의 pty 번호 공간을 만든다. 없으면 호스트의
		// devpts 인스턴스를 공유해 다른 컨테이너의 터미널이 보인다.
		// gid=5 는 Debian 계열의 tty 그룹이고, mode=0620 은 그 관례다.
		Data: "newinstance,ptmxmode=0666,mode=0620,gid=5",
		Why:  "가상 터미널. 로그인 세션과 systemd 의 콘솔 처리가 이것을 쓴다",
	},
}

// MountContainerRuntime 은 실행 시점에만 존재해야 하는 마운트들을 올린다.
// pivot_root 이후에 호출한다.
func MountContainerRuntime(trace func(string, ...any)) error {
	for _, m := range runtimeMounts {
		if _, err := os.Stat(m.Target); os.IsNotExist(err) {
			if err := os.MkdirAll(m.Target, 0o755); err != nil {
				return fmt.Errorf("%s 생성: %w", m.Target, err)
			}
		}
		if err := syscall.Mount(m.Source, m.Target, m.FSType, m.Flags, m.Data); err != nil {
			return fmt.Errorf("%s (%s) 마운트: %w [%s]", m.Target, m.FSType, err, m.Why)
		}
		trace("%s (%s) 마운트 완료", m.Target, m.FSType)
	}
	return linkPtmx(trace)
}

// linkPtmx 는 /dev/ptmx 를 새 devpts 인스턴스의 것으로 바꾼다.
//
// 이미지의 /dev/ptmx 는 호스트 devpts 를 가리키는 char device(5,2) 다. 그대로
// 두면 newinstance 로 만든 우리 인스턴스가 아니라 엉뚱한 곳에서 pty 를 할당받는다.
// mknod 는 user namespace 안에서 막혀 있으므로 bind mount 로 덮어씌운다.
func linkPtmx(trace func(string, ...any)) error {
	const src, dst = "/dev/pts/ptmx", "/dev/ptmx"
	if _, err := os.Stat(src); err != nil {
		trace("%s 없음 — ptmx 연결 건너뜀", src)
		return nil
	}
	if err := syscall.Mount(src, dst, "", syscall.MS_BIND, ""); err != nil {
		return fmt.Errorf("%s -> %s bind mount: %w", src, dst, err)
	}
	trace("%s 를 %s 로 연결", src, dst)
	return nil
}
