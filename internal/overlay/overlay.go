// Package overlay 는 이미지를 읽기 전용으로 공유하고 컨테이너마다 쓰기 레이어를
// 따로 얹는다.
//
// Stage 8 까지는 모든 컨테이너가 같은 이미지 디렉터리에 직접 썼다. Stage 3 에서
// idmapped mount 를 걸어 컨테이너 root 가 이미지를 소유하게 만든 순간부터
// 이미지는 쓰기 가능해졌고, 컨테이너 하나의 변경이 다른 모든 컨테이너에 남았다.
// Stage 6 의 .oldroot 사고가 그 결과였다.
//
// 이 패키지의 함수는 부모(호스트 root) 에서, 호스트의 mount namespace 안에서
// 실행된다. 자식은 이미 만들어진 merged 를 pivot_root 할 뿐이다.
package overlay

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/baro/gontainer/internal/mountns"
)

// Layout 은 컨테이너 하나의 레이어 구성이다.
//
//	Image  공유 이미지. 절대 변하지 않는다.
//	Lower  Image 의 idmapped 사본이 걸리는 자리. 읽기 전용
//	Upper  이 컨테이너의 변경분. stop 후에도 남고 delete 가 지운다
//	Work   overlayfs 가 원자적 연산에 쓰는 자리. Upper 와 같은 파일시스템이어야 한다
//	Merged 둘이 겹쳐 보이는 결과. 컨테이너의 루트가 된다
type Layout struct {
	Image  string
	Lower  string
	Upper  string
	Work   string
	Merged string
}

// New 는 dir 아래에 레이어를 배치한다. dir 은 컨테이너의 상태 디렉터리다.
func New(dir, image string) *Layout {
	return &Layout{
		Image:  image,
		Lower:  filepath.Join(dir, "lower"),
		Upper:  filepath.Join(dir, "upper"),
		Work:   filepath.Join(dir, "work"),
		Merged: filepath.Join(dir, "merged"),
	}
}

// Mount 는 레이어를 겹쳐 Merged 를 만든다.
//
// # 왜 매핑을 lower 에 거는가
//
// 자연스러운 순서는 overlay 를 먼저 쌓고 그 결과에 idmapped mount 를 거는
// 것이겠지만, 커널이 거부한다. overlayfs 슈퍼블록은 idmapped mount 의 대상이
// 아니어서 mount_setattr(MOUNT_ATTR_IDMAP) 이 EINVAL 이다 (6.8 에서 실측).
//
// 그래서 순서를 뒤집어 lower 에 먼저 매핑을 건다. overlayfs 는 5.19 부터
// idmapped lower layer 를 지원한다. 그러면 Merged 자체에는 매핑이 필요 없다 —
// 이미지의 파일은 lower 의 매핑을 거쳐 이미 hostUID 로 보이고, 컨테이너가 새로
// 쓰는 파일은 애초에 hostUID 로 만들어진다. 마지막 hostUID -> 0 변환은 컨테이너의
// user namespace 가 해준다.
//
// # 왜 부모가, 호스트의 mount namespace 에서 하는가
//
// idmapped mount 는 대상 파일시스템이 마운트된 user namespace 에서
// CAP_SYS_ADMIN 을 요구한다. 이미지가 놓인 ext4 는 호스트 root 가 initial
// user namespace 에서 마운트한 것이므로 자식은 만들 수 없다. lower 가 있어야
// overlay 를 쌓을 수 있으니 overlay 도 여기서 만든다.
func (l *Layout) Mount(usernsFD, hostUID, hostGID int, trace func(string, ...any)) error {
	for _, d := range []string{l.Lower, l.Upper, l.Work, l.Merged} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return fmt.Errorf("오버레이 디렉터리 %s: %w", d, err)
		}
	}

	// upper 루트의 소유권이 그대로 컨테이너 / 의 소유권이 된다. lower 에만
	// 있는 디렉터리는 매핑을 거쳐 hostUID 로 보이지만, 루트는 upper 가 늘
	// 존재하므로 upper 쪽이 이긴다. 호스트 root 소유로 두면 컨테이너가 / 에
	// 아무것도 만들 수 없다.
	//
	// 마운트한 뒤에 chown 하면 이미 만들어진 merged 의 속성에 곧바로 반영되지
	// 않는다. 반드시 마운트 전에 해야 한다.
	if err := os.Chown(l.Upper, hostUID, hostGID); err != nil {
		return fmt.Errorf("upper 소유권 이전: %w", err)
	}

	fd, err := mountns.NewIdmappedMount(l.Image, usernsFD)
	if err != nil {
		return err
	}
	err = mountns.AttachIdmappedRoot(int(fd.Fd()), l.Lower)
	fd.Close()
	if err != nil {
		return err
	}
	trace("lower 준비 — %s 의 idmapped 사본 (읽기 전용)", l.Image)

	opts := fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s", l.Lower, l.Upper, l.Work)
	if err := unix.Mount("overlay", l.Merged, "overlay", 0, opts); err != nil {
		_ = unix.Unmount(l.Lower, unix.MNT_DETACH)
		return fmt.Errorf("overlay 마운트(%s): %w", l.Merged, err)
	}
	trace("overlay 마운트 — 컨테이너 루트 %s (쓰기는 %s 로만 간다)", l.Merged, l.Upper)
	return nil
}

// Unmount 는 겹친 것을 걷어낸다. Upper 는 지우지 않는다.
//
// 그래서 stop 후 다시 run 하면 컨테이너가 만들어둔 파일이 그대로 남아 있다.
// 컨테이너가 상태를 갖는다는 뜻이며, LXC 와 Docker 도 같다. 지우는 것은
// delete 의 일이다.
func (l *Layout) Unmount() error {
	// merged 를 먼저 걷어야 lower 의 참조가 풀린다.
	var errs []error
	for _, m := range []string{l.Merged, l.Lower} {
		// MNT_DETACH 는 지연 언마운트다. 컨테이너가 방금 죽었어도 커널이
		// 참조를 아직 놓지 않았을 수 있어 즉시 언마운트는 EBUSY 가 나기 쉽다.
		if err := unix.Unmount(m, unix.MNT_DETACH); err != nil && !errors.Is(err, unix.EINVAL) {
			errs = append(errs, fmt.Errorf("umount %s: %w", m, err))
		}
	}
	return errors.Join(errs...)
}

// Cleanup 은 이름만 알 때 남은 마운트를 걷어낸다.
//
// 관리 프로세스가 SIGKILL 로 죽으면 정리가 돌지 못해 마운트가 남는다. 그 상태로
// 상태 디렉터리를 지우면 삭제가 merged 를 통과해 버리므로, delete 가 먼저 부른다.
func Cleanup(dir string) error {
	return New(dir, "").Unmount()
}
