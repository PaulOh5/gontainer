// Package image 는 컨테이너 이미지(rootfs) 의 레이아웃을 다룬다.
package image

import (
	"fmt"
	"os"
	"path/filepath"
)

// OldRootDir 은 pivot_root 가 옛 루트를 옮겨둘 디렉터리 이름이다.
// internal/mountns 의 oldRootName 과 같아야 한다.
const OldRootDir = ".oldroot"

// Prepare 는 이미지가 컨테이너 루트로 쓰일 수 있는 상태인지 확인하고
// 부족한 것을 채운다. 호스트 root 권한이 필요하다.
//
// 컨테이너 실행마다가 아니라 이미지를 전개한 뒤 한 번 하면 되는 일이다.
// 현재는 실행할 때마다 호출하지만 멱등이라 문제 없다.
func Prepare(rootfs string) error {
	fi, err := os.Stat(rootfs)
	if err != nil {
		return fmt.Errorf("rootfs 확인: %w", err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("rootfs 가 디렉터리가 아님: %s", rootfs)
	}

	// pivot_root 는 put_old 디렉터리를 만들어주지 않는다. 그리고 자식은
	// 컨테이너 root 라서 호스트 root 소유인 이미지에 디렉터리를 만들 수 없다.
	// (Stage 3 이후에는 idmapped mount 덕에 가능해지지만, pivot_root 시점에는
	//  아직 루트가 바뀌기 전이라 부모가 미리 만들어두는 편이 단순하다.)
	if err := os.MkdirAll(filepath.Join(rootfs, OldRootDir), 0o700); err != nil {
		return fmt.Errorf("pivot_root 용 %s 생성: %w", OldRootDir, err)
	}
	return nil
}
