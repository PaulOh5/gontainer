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
