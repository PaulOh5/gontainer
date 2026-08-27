package mountns

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// NewIdmappedMount 는 rootfs 서브트리를 복제해 uid 시프트를 걸고, 아직 어디에도
// 걸리지 않은 "떠 있는 마운트" 의 파일 디스크립터를 돌려준다.
//
// 이 함수는 부모(호스트 root, initial user namespace) 에서만 호출할 수 있다.
// idmapped mount 를 만들려면 그 파일시스템이 마운트된 user namespace 에서
// CAP_SYS_ADMIN 이 필요한데, rootfs 가 놓인 ext4 는 호스트 root 가 initial
// user namespace 에서 마운트한 것이다. 자식은 새 user namespace 소속이라
// 그 권한이 없어 EPERM 이 난다.
//
// 어디에 걸지는 두 갈래다.
//
//   - 직접 마운트(--no-overlay): 자식이 자기 mount namespace 안에서 건다.
//     부모의 mount namespace 는 호스트 그 자체라서 부모가 걸면 호스트를
//     오염시킨다. 그래서 부모가 만들어 fd 로 넘기고 자식이 거는 구조가 된다.
//   - overlay(기본): 부모가 호스트의 mount namespace 에 건다. overlayfs 의
//     lower 로 쓰려면 마운트가 경로로 존재해야 하고, overlay 를 쌓는 것도
//     부모의 일이기 때문이다. 대신 부모가 정리를 책임진다
//     (internal/overlay.Layout.Unmount).
//
// 순서에 이유가 있다. idmapped mount 는 마운트가 트리에 걸린 뒤에는 설정할 수
// 없다. open_tree 로 걸리지 않은 상태의 마운트를 먼저 만들고, 속성을 확정한
// 다음에 걸어야 한다. bind mount 는 "만들면서 곧바로 거는" 방식이라 이 용도로
// 쓸 수 없다.
func NewIdmappedMount(rootfs string, usernsFd int) (*os.File, error) {
	// rootfs 서브트리의 복제본을 만든다. 아직 마운트 트리 어디에도 없다.
	// OPEN_TREE_CLONE 없이 부르면 기존 마운트를 가리키는 fd 만 얻는다.
	fd, err := unix.OpenTree(unix.AT_FDCWD, rootfs,
		unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC|unix.AT_RECURSIVE)
	if err != nil {
		return nil, fmt.Errorf("open_tree(%s, OPEN_TREE_CLONE): %w", rootfs, err)
	}
	f := os.NewFile(uintptr(fd), "idmapped-rootfs")

	// 이 마운트에 uid/gid 시프트를 건다. 매핑은 usernsFd 가 가리키는 user
	// namespace 에서 읽는다. AT_EMPTY_PATH 는 "경로가 아니라 fd 자체가 대상"
	// 이라는 뜻이고, AT_RECURSIVE 는 하위 마운트까지 적용한다.
	//
	// 전파 속성도 여기서 private 으로 못박는다. OPEN_TREE_CLONE 은 원본의 전파
	// 속성까지 복제하는데, 부모의 mount namespace 에서 / 는 shared 이므로 그
	// 서브트리 복제본도 shared 가 된다. 자식이 MakeRootPrivate 로 끊는 것은
	// 그 시점에 존재하던 마운트뿐이고, 나중에 move_mount 로 들어온 이 마운트는
	// 자기 속성을 그대로 갖고 들어온다. shared 인 채로 두면 pivot_root 가
	// EINVAL 로 거부한다.
	attr := &unix.MountAttr{
		Attr_set:    unix.MOUNT_ATTR_IDMAP,
		Userns_fd:   uint64(usernsFd),
		Propagation: unix.MS_PRIVATE,
	}
	if err := unix.MountSetattr(fd, "", unix.AT_EMPTY_PATH|unix.AT_RECURSIVE, attr); err != nil {
		f.Close()
		return nil, fmt.Errorf("mount_setattr(MOUNT_ATTR_IDMAP): %w", err)
	}
	return f, nil
}

// AttachIdmappedRoot 는 떠 있는 마운트를 target 경로에 건다.
//
// 걸고 나면 target 은 마운트 포인트가 되므로, 그 위에서 pivot_root 를 할 때
// self-bind 가 따로 필요 없다. 어느 mount namespace 에 거는지는 호출자에
// 달렸다 — NewIdmappedMount 주석 참고.
func AttachIdmappedRoot(mountFd int, target string) error {
	err := unix.MoveMount(mountFd, "", unix.AT_FDCWD, target, unix.MOVE_MOUNT_F_EMPTY_PATH)
	if err != nil {
		return fmt.Errorf("move_mount(-> %s): %w", target, err)
	}
	return nil
}
