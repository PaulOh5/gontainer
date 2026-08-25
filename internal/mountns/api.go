package mountns

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// APIMount 는 커널이 제공하는 가상 파일시스템 하나를 기술한다.
// pivot_root 이후의 rootfs 는 이것들이 없으면 거의 아무것도 못 한다.
type APIMount struct {
	Source string
	Target string
	FSType string
	Flags  uintptr
	Data   string

	// Why 는 이 마운트가 필요한 이유다. 실패했을 때 무엇이 깨지는지 알려준다.
	Why string
}

// APIMounts 는 pivot_root 직후에 올려야 하는 것들이다.
//
// 순서가 있다. /proc 이 없으면 ps 도 mount 도 자기 상태를 못 읽고,
// /dev/pts 는 /dev 가 먼저 있어야 한다.
var APIMounts = []APIMount{
	{
		Source: "proc", Target: "/proc", FSType: "proc",
		Flags: syscall.MS_NOSUID | syscall.MS_NODEV | syscall.MS_NOEXEC,
		Why:   "프로세스 목록. 이게 호스트 것이면 컨테이너가 호스트 프로세스를 전부 본다",
	},
	{
		Source: "sysfs", Target: "/sys", FSType: "sysfs",
		Flags: syscall.MS_NOSUID | syscall.MS_NODEV | syscall.MS_NOEXEC | syscall.MS_RDONLY,
		Why:   "커널 오브젝트 트리. systemd 가 요구한다",
	},
}

// MountAPIFilesystems 는 APIMounts 를 차례로 올린다.
//
// 실패한 것을 조용히 넘기지 않는다. 어떤 것이 왜 실패했는지가 이 단계의
// 학습 대상이다 — user namespace 안에서는 파일시스템 종류마다 마운트 조건이
// 다르고, 그 조건이 다른 namespace 의 소유권과 얽혀 있다.
func MountAPIFilesystems(trace func(string, ...any)) error {
	var failures []error
	for _, m := range APIMounts {
		if _, err := os.Stat(m.Target); err != nil {
			failures = append(failures, fmt.Errorf("%s: 마운트 지점이 없음: %w", m.Target, err))
			continue
		}
		err := syscall.Mount(m.Source, m.Target, m.FSType, m.Flags, m.Data)
		if err != nil {
			trace("%s (%s) 마운트 실패: %v  [%s]", m.Target, m.FSType, err, m.Why)
			failures = append(failures, fmt.Errorf("%s (%s): %w", m.Target, m.FSType, err))
			continue
		}
		trace("%s (%s) 마운트 완료", m.Target, m.FSType)
	}
	return errors.Join(failures...)
}

// MountCgroup 은 컨테이너 안에 cgroup v2 계층을 올린다.
//
// /sys 는 읽기 전용으로 올렸지만 그 아래에 다른 파일시스템을 마운트하는 것은
// 막히지 않는다. 읽기 전용은 그 파일시스템의 내용에 대한 것이지 마운트 트리
// 조작에 대한 제약이 아니다.
//
// CLONE_NEWCGROUP 과 짝을 이룬다. cgroup namespace 없이 이것만 마운트하면
// 컨테이너가 호스트의 cgroup 트리 전체를 보게 되고, /proc/self/cgroup 에도
// /gontainer/<name> 같은 호스트 경로가 그대로 노출된다.
func MountCgroup(trace func(string, ...any)) error {
	const target = "/sys/fs/cgroup"
	if _, err := os.Stat(target); err != nil {
		trace("%s 없음 — cgroup 마운트 건너뜀", target)
		return nil
	}
	flags := uintptr(syscall.MS_NOSUID | syscall.MS_NODEV | syscall.MS_NOEXEC)
	if err := syscall.Mount("cgroup2", target, "cgroup2", flags, ""); err != nil {
		return fmt.Errorf("%s (cgroup2) 마운트: %w", target, err)
	}
	trace("%s (cgroup2) 마운트 완료", target)
	return nil
}

// BindFile 은 파일 하나를 target 위에 bind mount 한다.
//
// 이미지 안의 파일을 고치는 대신 덮어씌우는 방식이다. 이미지는 여러 컨테이너가
// 공유하므로 직접 쓰면 서로를 덮어쓴다. bind mount 는 이 컨테이너의 mount
// namespace 안에서만 보이므로 이미지가 그대로 남는다.
//
// pivot_root 보다 먼저 호출해야 한다. 루트를 바꾼 뒤에는 source 가 가리키는
// 호스트 경로에 닿을 수 없기 때문이다. 따라서 target 은 rootfs 를 앞에 붙인
// 경로여야 한다.
//
// 마운트 지점이 실재해야 하는데, 그 보장은 image.Prepare 가 한다. bind mount 는
// 대상이 없으면 ENOENT 이고, Ubuntu 이미지의 /etc/resolv.conf 는 대상이 없는
// 심볼릭 링크로 들어 있다.
func BindFile(source, target string, trace func(string, ...any)) error {
	if err := syscall.Mount(source, target, "", syscall.MS_BIND, ""); err != nil {
		return fmt.Errorf("bind mount %s -> %s: %w", source, target, err)
	}
	trace("%s 를 %s 로 bind mount", source, target)
	return nil
}
