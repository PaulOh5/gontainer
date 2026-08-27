// Package console 은 컨테이너의 콘솔용 가상 터미널을 다룬다.
package console

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// PTY 는 가상 터미널 한 쌍이다.
//
// Master 는 호스트가 쥐고, Slave 는 컨테이너의 /dev/console 이 된다.
// 컨테이너가 콘솔에 쓴 것이 Master 에서 읽히고, Master 에 쓴 것이 컨테이너의
// 콘솔 입력이 된다.
type PTY struct {
	Master *os.File
	Slave  *os.File

	// SlavePath 는 /dev/pts/N 이다. 컨테이너의 /dev/console 에 bind mount 할 때
	// fd 가 아니라 이 경로를 쓴다 — 이유는 BindConsole 주석 참고.
	SlavePath string
}

// Open 은 새 pty 쌍을 연다.
//
// 왜 pty 가 필요한가:
//
// 컨테이너의 /dev/console 을 호스트 프로세스의 출력에 그냥 연결할 수 없다.
// bind mount 는 소스가 파일시스템 상의 경로여야 하는데, 표준 출력은 대개
// 익명 파이프이고 파이프에는 경로가 없다(mount 가 EINVAL 이다).
//
// pty 의 slave 는 /dev/pts/N 이라는 실재하는 장치 파일이므로 bind mount 할 수
// 있다. 게다가 systemd 는 콘솔이 진짜 터미널이기를 기대하는 동작이 여럿 있어
// 파이프보다 pty 가 맞다. systemd-nspawn 과 LXC 도 같은 방식을 쓴다.
func Open() (*PTY, error) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		return nil, fmt.Errorf("/dev/ptmx 열기: %w", err)
	}

	// slave 는 잠긴 상태로 만들어진다. 풀어야 열 수 있다.
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		master.Close()
		return nil, fmt.Errorf("pty 잠금 해제: %w", err)
	}

	n, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		master.Close()
		return nil, fmt.Errorf("pty 번호 조회: %w", err)
	}

	slavePath := fmt.Sprintf("/dev/pts/%d", n)
	slave, err := os.OpenFile(slavePath, os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		master.Close()
		return nil, fmt.Errorf("%s 열기: %w", slavePath, err)
	}
	return &PTY{Master: master, Slave: slave, SlavePath: slavePath}, nil
}

// Chown 은 slave 의 소유권을 컨테이너의 uid 로 넘긴다.
//
// pty slave 는 호스트 root 소유로 만들어지고 모드가 0620 이다. 컨테이너는
// user namespace 안에서 다른 uid 로 돌기 때문에, 그대로 두면 자기 콘솔에
// 쓸 수 없다(EACCES). 파일 소유권 문제라는 점에서 Stage 3 의 rootfs 와 같지만,
// devpts 는 idmapped mount 를 지원하지 않으므로 chown 이 답이다.
// cgroup 위임과 같은 상황이다.
func (p *PTY) Chown(uid, gid int) error {
	if err := os.Chown(p.SlavePath, uid, gid); err != nil {
		return fmt.Errorf("pty slave 소유권 이전(%s): %w", p.SlavePath, err)
	}
	return nil
}

// CloseSlave 는 부모가 들고 있던 slave 쪽을 닫는다.
//
// 자식에게 넘긴 뒤 부모는 이것을 닫아야 한다. 열어둔 채로 두면 컨테이너가
// 끝나도 slave 를 여는 프로세스가 남아 있는 셈이라 Master 의 읽기가 EOF 를
// 만나지 못하고 영원히 블록된다.
func (p *PTY) CloseSlave() {
	if p.Slave != nil {
		p.Slave.Close()
		p.Slave = nil
	}
}

// Close 는 남은 것을 모두 닫는다.
func (p *PTY) Close() {
	p.CloseSlave()
	if p.Master != nil {
		p.Master.Close()
		p.Master = nil
	}
}
