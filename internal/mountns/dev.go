package mountns

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// devNodes 는 컨테이너의 /dev 에 있어야 하는 장치들이다.
//
// user namespace 안에서는 root 라도 mknod 가 EPERM 이다. 그래서 호스트의 노드를
// bind mount 해서 가져온다. 이미 존재하는 노드를 여는 것에는 제약이 없다.
var devNodes = []string{"null", "zero", "full", "random", "urandom", "tty"}

// MountDev 는 컨테이너의 /dev 를 tmpfs 로 만들고 필요한 장치를 채운다.
//
// 왜 이미지의 /dev 를 그대로 쓰지 않는가:
//
// 단순한 명령을 실행할 때는 이미지에 들어 있는 노드로 충분하다. 실제로 Stage 2
// 에서는 그렇게 했다. 그러나 systemd 는 /dev 가 **마운트 포인트일 것**을 요구한다.
// systemd 의 mount_setup 은 이미 마운트된 경로는 건너뛰지만, 그렇지 않으면
// devtmpfs 를 직접 올리려 하고 user namespace 안에서는 그것이 EPERM 이다.
//
//	Failed to mount devtmpfs (type devtmpfs) on /dev: Operation not permitted
//	[!!!!!!] Failed to mount API filesystems.
//
// systemd-nspawn 과 LXC 가 /dev 에 tmpfs 를 올리고 노드를 bind mount 하는 이유가
// 이것이다.
//
// pivot_root 보다 먼저 호출해야 한다. 소스가 호스트의 /dev 이기 때문이다.
// 따라서 rootfs 를 앞에 붙인 경로를 대상으로 삼는다.
func MountDev(rootfs, consolePath string, trace func(string, ...any)) error {
	target := filepath.Join(rootfs, "dev")

	// mode=755 는 관례다. size 를 제한해 컨테이너가 여기에 대용량 파일을 만들어
	// 호스트 메모리를 소진하는 것을 막는다.
	flags := uintptr(syscall.MS_NOSUID | syscall.MS_STRICTATIME)
	if err := syscall.Mount("tmpfs", target, "tmpfs", flags, "mode=755,size=64k"); err != nil {
		return fmt.Errorf("%s (tmpfs) 마운트: %w", target, err)
	}
	trace("%s 를 tmpfs 로 마운트", target)

	for _, n := range devNodes {
		if err := bindDevNode("/dev/"+n, filepath.Join(target, n)); err != nil {
			return err
		}
	}
	trace("장치 노드 bind: %v", devNodes)

	// 콘솔. 소스는 부모가 할당한 pty slave 다.
	if consolePath != "" {
		if err := bindDevNode(consolePath, filepath.Join(target, "console")); err != nil {
			return fmt.Errorf("콘솔 연결: %w", err)
		}
		trace("%s 를 컨테이너 콘솔에 연결", consolePath)
	}

	// /dev/pts, /dev/shm 은 pivot_root 이후 MountContainerRuntime 이 올린다.
	// 그 마운트 지점을 여기서 미리 만들어 둔다 — tmpfs 라 비어 있기 때문이다.
	for _, d := range []string{"pts", "shm"} {
		if err := os.Mkdir(filepath.Join(target, d), 0o755); err != nil && !os.IsExist(err) {
			return fmt.Errorf("%s/%s 생성: %w", target, d, err)
		}
	}

	// /dev/ptmx 는 MountContainerRuntime 이 /dev/pts/ptmx 로 덮어씌운다.
	// 그 대상이 될 빈 파일을 만들어 둔다.
	if err := touch(filepath.Join(target, "ptmx")); err != nil {
		return err
	}

	// 표준 심볼릭 링크들. 이미지에는 있었지만 tmpfs 로 덮었으므로 다시 만든다.
	links := map[string]string{
		"fd":     "/proc/self/fd",
		"stdin":  "/proc/self/fd/0",
		"stdout": "/proc/self/fd/1",
		"stderr": "/proc/self/fd/2",
	}
	for name, dest := range links {
		if err := os.Symlink(dest, filepath.Join(target, name)); err != nil && !os.IsExist(err) {
			return fmt.Errorf("%s/%s 링크 생성: %w", target, name, err)
		}
	}
	return nil
}

// bindDevNode 는 장치 노드 하나를 bind mount 한다.
//
// bind mount 는 대상이 실재해야 하는데 tmpfs 는 비어 있다. 빈 일반 파일을
// 만들어 마운트 지점으로 쓴다 — 마운트되고 나면 그 위에 장치가 얹히므로
// 원래 파일 종류는 문제가 되지 않는다.
func bindDevNode(source, target string) error {
	if _, err := os.Stat(source); err != nil {
		return nil // 호스트에 없는 장치는 건너뛴다
	}
	if err := touch(target); err != nil {
		return err
	}
	if err := syscall.Mount(source, target, "", syscall.MS_BIND, ""); err != nil {
		return fmt.Errorf("%s -> %s bind mount: %w", source, target, err)
	}
	return nil
}

func touch(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o666)
	if err != nil {
		return fmt.Errorf("%s 생성: %w", path, err)
	}
	return f.Close()
}
