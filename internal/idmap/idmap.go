// Package idmap 은 user namespace 의 uid/gid 매핑을 다룬다.
//
// 이 패키지는 부모(호스트) 컨텍스트에서만 쓰인다. 자식은 자기 매핑을 스스로 쓸 수
// 없다 — 새 user namespace 안에서는 매핑되지 않은 상태라 권한이 없기 때문이다.
package idmap

import (
	"fmt"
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

// SysProcIDMap 은 os/exec 에 넘길 형태로 변환한다.
//
// 매핑은 clone(2) 과 exec(2) 사이에 기록되어야 하는데 그 구간은 사용자 코드가
// 도달할 수 없다. 매핑 전에 exec 이 일어나면 자식은 매핑 범위 밖이라 nobody 가
// 되고, uid != 0 상태의 exec 이 capability 까지 전부 떨어뜨린다.
// Go 런타임만 그 구간에 끼어들 수 있어서 이 경로를 쓴다.
// 자세한 순서는 cmd/gontainer/run.go 참고.
func (m Mapping) SysProcIDMap() syscall.SysProcIDMap {
	return syscall.SysProcIDMap{
		ContainerID: int(m.ContainerID),
		HostID:      int(m.HostID),
		Size:        int(m.Size),
	}
}

// Default 는 gontainer 의 표준 매핑이다.
// /etc/subuid 의 baro:100000:65536 과 같은 구간을 쓴다 (설계문서 3.1).
// root 로 실행하므로 newuidmap 헬퍼는 필요 없지만, 이미 예약된 구간을 재사용하면
// 호스트의 다른 용도와 충돌하지 않는다.
var Default = Mapping{ContainerID: 0, HostID: 100000, Size: 65536}
