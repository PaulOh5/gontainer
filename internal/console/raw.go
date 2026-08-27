package console

import (
	"os"

	"golang.org/x/sys/unix"
)

// IsTerminal 은 fd 가 터미널인지 본다.
//
// 파이프나 파일로 리다이렉트된 경우에는 raw 모드를 걸 대상이 없다.
func IsTerminal(fd int) bool {
	_, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	return err == nil
}

// MakeRaw 는 터미널을 raw 모드로 바꾸고 되돌리는 함수를 준다.
//
// 왜 필요한가:
//
// pty 를 컨테이너 프로세스에 붙이면 에코를 하는 주체가 둘이 된다. 호스트
// 터미널이 입력을 화면에 그리고(로컬 에코), 그 바이트를 받은 컨테이너 쪽
// pty 도 되돌려 보낸다. 같은 글자가 두 번 보이는 이유다.
//
// 게다가 호스트 터미널은 canonical 모드라 엔터를 칠 때까지 입력을 모아둔다.
// 대화형 셸은 글자 단위로 반응해야 하므로(탭 완성, 화살표 키, Ctrl+C) 이것도
// 방해가 된다.
//
// raw 모드는 호스트 터미널에서 에코, 줄 편집, 시그널 해석, 출력 가공을 모두
// 끄고 바이트를 그대로 흘려보내게 한다. 그 역할은 컨테이너 안의 pty 가
// 대신하고, 호스트는 통로가 된다. ssh 와 docker exec -it 이 하는 일과 같다.
func MakeRaw(fd int) (func(), error) {
	old, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return nil, err
	}
	raw := *old

	// 입력: 개행 변환과 흐름 제어(Ctrl+S/Ctrl+Q)를 끈다.
	raw.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP |
		unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
	// 출력: \n 을 \r\n 으로 바꾸는 가공을 끈다. 컨테이너 pty 가 이미 한다.
	raw.Oflag &^= unix.OPOST
	// 로컬: 에코, 줄 편집(canonical), 시그널 해석을 끈다.
	raw.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	raw.Cflag &^= unix.CSIZE | unix.PARENB
	raw.Cflag |= unix.CS8
	// 한 글자만 들어와도 즉시 읽는다.
	raw.Cc[unix.VMIN] = 1
	raw.Cc[unix.VTIME] = 0

	if err := unix.IoctlSetTermios(fd, unix.TCSETS, &raw); err != nil {
		return nil, err
	}
	return func() { _ = unix.IoctlSetTermios(fd, unix.TCSETS, old) }, nil
}

// SyncWinsize 는 호스트 터미널의 크기를 pty 에 알려준다.
//
// 크기를 맞추지 않으면 pty 는 기본값(0x0 이거나 80x24)으로 남는다. 컨테이너
// 안의 셸은 그 값을 믿고 줄바꿈 위치를 계산하므로, 넓은 창에서 긴 명령을
// 편집하면 커서가 엉뚱한 곳으로 간다. vim 같은 전체 화면 프로그램은 아예
// 좁은 영역만 쓴다.
func (p *PTY) SyncWinsize(from int) error {
	ws, err := unix.IoctlGetWinsize(from, unix.TIOCGWINSZ)
	if err != nil {
		return err
	}
	return unix.IoctlSetWinsize(int(p.Master.Fd()), unix.TIOCSWINSZ, ws)
}

// StdinIsTerminal 은 표준 입력이 터미널인지 본다.
func StdinIsTerminal() bool { return IsTerminal(int(os.Stdin.Fd())) }
