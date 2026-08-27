// Package mountns 는 컨테이너의 마운트 트리를 구성한다.
//
// 이 패키지의 함수들은 전부 자식 컨텍스트에서, 새 mount namespace 안에서 실행된다.
// 호스트에서 호출하면 호스트의 마운트 트리를 망가뜨린다.
package mountns

import (
	"fmt"
	"path/filepath"
	"syscall"
)

// oldRootName 은 pivot_root 가 옛 루트를 옮겨둘 디렉터리다.
// rootfs 안에 있어야 하고, pivot_root 직후 분리된다.
const oldRootName = ".oldroot"

// MakeRootPrivate 는 마운트 전파를 끊는다.
//
// CLONE_NEWNS 는 마운트 테이블을 복사할 뿐, 복사본과 원본을 분리하지 않는다.
// 둘은 peer group 으로 연결된 채라 새 namespace 에서 mount 한 것이 호스트로
// 그대로 새어나간다.
//
// MS_PRIVATE 가 그 연결을 끊고, MS_REC 가 서브트리 전체에 적용한다.
// systemd 는 부팅 시 / 를 rshared 로 만들기 때문에 이 작업 없이는 아무것도
// 격리되지 않는다.
//
// 게다가 이것은 선택이 아니라 pivot_root 의 전제조건이다. 새 루트의 부모
// 마운트가 shared 면 커널은 pivot_root 를 EINVAL 로 거부한다. 루트 교체가
// peer group 을 타고 호스트로 전파되면 호스트의 루트까지 바뀌기 때문이다.
//
// 인자 4개 중 3개가 비어 있는 것은 새 마운트가 아니라 기존 마운트의 속성
// 변경이기 때문이다. source, fstype, data 가 필요 없다.
func MakeRootPrivate() error {
	if err := syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("/ 를 rprivate 로 변경: %w", err)
	}
	return nil
}

// PivotRoot 는 컨테이너의 루트를 rootfs 로 교체한다.
//
// chroot 가 아니라 pivot_root 를 쓴다. chroot 는 프로세스의 루트 포인터만 바꿀 뿐
// 옛 루트가 마운트 트리에 그대로 남아 있어서, 현재 디렉터리를 루트 밖에 두고
// ".." 를 반복하면 빠져나갈 수 있다. pivot_root 는 옛 루트를 마운트 트리에서
// 통째로 떼어내므로 참조할 대상 자체가 사라진다.
//
// 호출 전에 MakeRootPrivate 가 끝나 있어야 한다.
//
// mountedHere 는 "rootfs 가 이 mount namespace 안에서 만들어진 마운트인가" 다.
// 단순히 마운트 포인트인지를 묻는 것이 아니다 — 아래 self-bind 주석 참고.
func PivotRoot(rootfs string, mountedHere bool) error {
	rootfs, err := filepath.Abs(rootfs)
	if err != nil {
		return fmt.Errorf("rootfs 경로 해석: %w", err)
	}

	// pivot_root 는 새 루트가 "마운트 포인트"일 것을 요구한다. 일반 디렉터리면
	// EINVAL 이다. rootfs 를 자기 자신에 bind mount 해서 마운트 포인트로 만든다.
	//
	// 그런데 조건이 하나 더 있고, 그것이 더 까다롭다. user namespace 와 함께
	// 만들어진 mount namespace 는 부모에게서 물려받은 마운트를 전부 잠근다
	// (MNT_LOCKED). 잠긴 마운트에는 pivot_root 가 EINVAL 이다 — 안에 감춰진
	// 마운트를 드러내는 통로가 되기 때문이다.
	//
	// 그래서 "이미 마운트 포인트인가" 가 아니라 "이 namespace 안에서 만들어진
	// 마운트인가" 를 따져야 한다. overlay 의 merged 는 부모가 호스트에서 만든
	// 것이라 마운트 포인트이면서도 잠겨 있으므로 self-bind 가 필요하다. 반대로
	// move_mount 로 여기서 건 idmapped mount 는 이 namespace 소속이라 필요 없다.
	//
	// self-bind 가 답이 되는 이유는 그 결과가 이 namespace 에서 새로 만들어진,
	// 잠기지 않은 마운트이기 때문이다.
	if !mountedHere {
		if err := syscall.Mount(rootfs, rootfs, "", syscall.MS_BIND|syscall.MS_REC, ""); err != nil {
			return fmt.Errorf("rootfs self-bind (%s): %w", rootfs, err)
		}
	}

	oldRoot := filepath.Join(rootfs, oldRootName)

	if err := syscall.PivotRoot(rootfs, oldRoot); err != nil {
		return fmt.Errorf("pivot_root(%s, %s): %w", rootfs, oldRoot, err)
	}

	// pivot_root 이후 현재 디렉터리는 아직 옛 루트를 가리킨다. 옮겨야 옛 루트를
	// 분리할 수 있다.
	if err := syscall.Chdir("/"); err != nil {
		return fmt.Errorf("chdir(/): %w", err)
	}
	return nil
}

// DetachOldRoot 는 pivot_root 가 남긴 옛 루트를 마운트 트리에서 떼어낸다.
//
// 이 시점까지는 컨테이너 안에서 /.oldroot 를 통해 호스트 파일시스템 전체가
// 보인다. 여기서 분리해야 격리가 완성된다.
//
// MNT_DETACH 는 지연 언마운트다. 옛 루트 아래에 마운트가 여러 겹 쌓여 있어서
// 즉시 언마운트는 EBUSY 가 나기 쉽다. 지연 언마운트는 마운트 트리에서 즉시
// 떼어내고 실제 해제는 마지막 참조가 사라질 때 한다.
func DetachOldRoot() error {
	target := "/" + oldRootName
	if err := syscall.Unmount(target, syscall.MNT_DETACH); err != nil {
		return fmt.Errorf("umount2(%s, MNT_DETACH): %w", target, err)
	}
	// 빈 디렉터리는 그대로 둔다.
	//
	// Stage 3 이전에는 rootfs 소유권 때문에 rmdir 이 어차피 실패했다. idmapped
	// mount 로 쓰기가 가능해지자 이 삭제가 실제로 성공하기 시작했고, 그 결과
	// 같은 이미지를 쓰는 다른 컨테이너의 pivot_root 가 ENOENT 로 깨졌다.
	// put_old 디렉터리는 이미지 레이아웃의 일부이며 image.Prepare 가 관리한다.
	return nil
}
