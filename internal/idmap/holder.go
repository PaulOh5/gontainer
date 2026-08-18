package idmap

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
)

// HolderSubcommand 는 holder 프로세스로 실행될 때의 숨은 argv[1] 이다.
const HolderSubcommand = "__idmap-holder"

// holderSyncFD 는 holder 가 부모의 종료 신호를 기다리는 fd 다.
const holderSyncFD = 3

// Holder 는 매핑만 담고 있는 껍데기 user namespace 다.
//
// 왜 필요한가:
//
// mount_setattr(MOUNT_ATTR_IDMAP) 은 "어떤 매핑을 쓸지" 를 user namespace 를
// 가리키는 파일 디스크립터로 받는다. 그런데 rootfs 는 컨테이너가 생기기 전에
// 준비되어야 하므로 컨테이너 자신의 user namespace 를 쓸 수 없다.
//
// 그래서 같은 매핑을 가진 user namespace 를 따로 하나 만들어 그 fd 를 쓴다.
// 커널은 namespace 의 정체성이 아니라 그 안의 매핑만 보므로, 매핑이 같으면
// 컨테이너의 것과 동일하게 동작한다. Incus 도 같은 구조를 쓴다.
//
// holder 는 아무 일도 하지 않고 파이프에서 대기만 한다. 살아 있는 동안
// 그 user namespace 가 유지되는 것이 존재 이유의 전부다.
type Holder struct {
	cmd  *os.Process
	stop *os.File // 닫으면 holder 가 종료한다
	ns   *os.File // /proc/<pid>/ns/user
}

// NewHolder 는 주어진 매핑을 가진 user namespace 를 만들고 그 fd 를 확보한다.
// 호출자는 반드시 Close 를 호출해야 한다.
func NewHolder(uid, gid Mapping) (*Holder, error) {
	stopR, stopW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("holder 정지 파이프: %w", err)
	}
	defer stopR.Close()

	cmd := exec.Command("/proc/self/exe", HolderSubcommand)
	cmd.ExtraFiles = []*os.File{stopR} // holder 에서 fd 3
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: syscall.CLONE_NEWUSER,
		// 매핑을 여기서 지정하지 않는다. holder 는 매핑 안으로 들어갈 필요가
		// 없고(아무 일도 안 하므로), 아래에서 직접 write 하는 과정 자체가
		// 컨테이너 본체와 대비되는 지점이다.
	}
	if err := cmd.Start(); err != nil {
		stopW.Close()
		return nil, fmt.Errorf("holder 프로세스 생성: %w", err)
	}

	h := &Holder{cmd: cmd.Process, stop: stopW}

	// 이미 살아서 exec 까지 끝난 프로세스에는 SysProcAttr.UidMappings 를 쓸 수
	// 없다. clone 과 exec 사이는 이미 지나갔다. 남은 방법은 /proc/<pid>/uid_map
	// 에 직접 write 하는 것뿐이고, 부모가 호스트 root 라서 허용된다.
	if err := writeMaps(cmd.Process.Pid, uid, gid); err != nil {
		h.Close()
		return nil, err
	}

	ns, err := os.Open(fmt.Sprintf("/proc/%d/ns/user", cmd.Process.Pid))
	if err != nil {
		h.Close()
		return nil, fmt.Errorf("holder 의 user namespace 열기: %w", err)
	}
	h.ns = ns
	return h, nil
}

// NSFd 는 mount_setattr 에 넘길 user namespace fd 다.
func (h *Holder) NSFd() int { return int(h.ns.Fd()) }

// Close 는 holder 를 정지시키고 자원을 정리한다.
func (h *Holder) Close() error {
	if h.stop != nil {
		h.stop.Close() // EOF -> holder 종료
		h.stop = nil
	}
	if h.cmd != nil {
		_, _ = h.cmd.Wait()
		h.cmd = nil
	}
	if h.ns != nil {
		err := h.ns.Close()
		h.ns = nil
		return err
	}
	return nil
}

// RunHolder 는 holder 프로세스의 본체다. 부모가 파이프를 닫을 때까지 대기한다.
func RunHolder() error {
	f := os.NewFile(holderSyncFD, "holder-stop")
	if f == nil {
		return fmt.Errorf("holder 정지 파이프(fd %d)가 없습니다", holderSyncFD)
	}
	_, _ = io.ReadFull(f, make([]byte, 1)) // 부모가 닫으면 EOF 로 풀린다
	return nil
}

// writeMaps 는 살아 있는 프로세스의 uid_map / gid_map 을 채운다.
//
// 매핑 파일은 프로세스당 한 번만 쓸 수 있고, 한 번의 write(2) 로 기록해야 한다.
func writeMaps(pid int, uid, gid Mapping) error {
	if err := writeOnce(fmt.Sprintf("/proc/%d/uid_map", pid), uid.String()); err != nil {
		return fmt.Errorf("holder uid_map: %w", err)
	}
	if err := writeOnce(fmt.Sprintf("/proc/%d/gid_map", pid), gid.String()); err != nil {
		return fmt.Errorf("holder gid_map: %w", err)
	}
	return nil
}

func writeOnce(path, value string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(value + "\n")
	return err
}
