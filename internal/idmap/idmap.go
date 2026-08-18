// Package idmap 은 user namespace 의 uid/gid 매핑을 다룬다.
//
// 이 패키지는 부모(호스트) 컨텍스트에서만 쓰인다. 자식은 자기 매핑을 스스로 쓸 수
// 없다 — 새 user namespace 안에서는 매핑되지 않은 상태라 권한이 없기 때문이다.
package idmap

import (
	"fmt"
	"os"
	"strings"
	"syscall"
)

// Mapping 은 /proc/<pid>/uid_map 또는 gid_map 한 줄에 대응한다.
//
// 커널이 요구하는 포맷은 공백으로 구분된 정수 셋이다.
//
//	<컨테이너 안에서의 ID>  <호스트에서의 ID>  <개수>
//
// 예를 들어 "0 100000 65536" 은 컨테이너의 0..65535 가 호스트의 100000..165535 에
// 대응한다는 뜻이다. 컨테이너 안에서 root(0) 인 프로세스는 호스트에서는 100000 번
// 사용자로 보이고, 호스트 파일에 대해서는 아무 특권이 없다.
type Mapping struct {
	ContainerID uint32
	HostID      uint32
	Size        uint32
}

func (m Mapping) String() string {
	return fmt.Sprintf("%d %d %d", m.ContainerID, m.HostID, m.Size)
}

// Default 는 gontainer 의 표준 매핑이다.
// /etc/subuid 의 baro:100000:65536 과 같은 구간을 쓴다 (설계문서 3.1).
// root 로 실행하므로 newuidmap 헬퍼는 필요 없지만, 이미 예약된 구간을 재사용하면
// 호스트의 다른 용도와 충돌하지 않는다.
var Default = Mapping{ContainerID: 0, HostID: 100000, Size: 65536}

// SysProcIDMap 은 os/exec 에 넘길 형태로 변환한다.
//
// 컨테이너 본체의 매핑은 Write 가 아니라 이쪽을 쓴다. 매핑은 clone(2) 과 exec(2)
// 사이에 기록되어야 하는데 그 구간은 사용자 코드가 도달할 수 없고, Go 런타임만
// 거기에 끼어들 수 있기 때문이다. 자세한 이유는 cmd/gontainer/run.go 참고.
func (m Mapping) SysProcIDMap() syscall.SysProcIDMap {
	return syscall.SysProcIDMap{
		ContainerID: int(m.ContainerID),
		HostID:      int(m.HostID),
		Size:        int(m.Size),
	}
}

// Result 는 Write 가 실제로 어떤 경로를 탔는지 알려준다. 학습용 관찰 지점이다.
type Result struct {
	SetgroupsBefore string // 매핑 시도 전의 /proc/<pid>/setgroups 값
	DeniedSetgroups bool   // gid_map 을 쓰려고 setgroups=deny 를 강제했는가
}

// Write 는 pid 프로세스의 uid_map 과 gid_map 을 직접 채운다.
//
// 컨테이너 본체에는 쓰지 않는다 — 그쪽은 SysProcIDMap 경로를 쓴다. 이 함수는
// 이미 살아서 대기 중인 프로세스에 매핑을 넣어야 할 때를 위한 것이다.
// Stage 3 의 idmapped mount 는 매핑만 담고 있는 holder 프로세스를 필요로 하는데,
// 그 holder 의 매핑이 정확히 이 경로로 기록된다.
//
// 매핑 파일은 프로세스당 한 번만 쓸 수 있고, 한 번의 write(2) 로 기록해야 한다.
func Write(pid int, uid, gid Mapping) (Result, error) {
	var res Result
	res.SetgroupsBefore = readSetgroups(pid)

	if err := writeOnce(procPath(pid, "uid_map"), uid.String()); err != nil {
		return res, fmt.Errorf("uid_map 쓰기: %w", err)
	}

	gidPath := procPath(pid, "gid_map")
	err := writeOnce(gidPath, gid.String())
	if err == nil {
		return res, nil
	}

	// gid_map 을 쓰는 쪽이 부모 user namespace 에서 CAP_SETGID 를 갖고 있지 않으면
	// 커널은 먼저 setgroups 를 막으라고 요구한다. CVE-2014-8989 대응으로,
	// 매핑되지 않은 그룹을 setgroups(2) 로 떨궈서 그룹 기반 거부 규칙을 우회하는
	// 공격을 막기 위한 것이다. gontainer 는 root 로 돌기 때문에 보통 여기 안 온다.
	if derr := writeOnce(procPath(pid, "setgroups"), "deny"); derr != nil {
		return res, fmt.Errorf("gid_map 쓰기 실패(%v), setgroups=deny 도 실패: %w", err, derr)
	}
	res.DeniedSetgroups = true

	if err := writeOnce(gidPath, gid.String()); err != nil {
		return res, fmt.Errorf("setgroups=deny 이후에도 gid_map 쓰기: %w", err)
	}
	return res, nil
}

// writeOnce 는 매핑 파일에 값을 단 한 번의 write(2) 로 기록한다.
// 커널은 이 파일들에 대해 부분 쓰기나 여러 번의 쓰기를 허용하지 않는다.
func writeOnce(path, value string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.WriteString(value + "\n"); err != nil {
		return err
	}
	return nil
}

func readSetgroups(pid int) string {
	b, err := os.ReadFile(procPath(pid, "setgroups"))
	if err != nil {
		return "<읽기 실패>"
	}
	return strings.TrimSpace(string(b))
}

func procPath(pid int, name string) string {
	return fmt.Sprintf("/proc/%d/%s", pid, name)
}
