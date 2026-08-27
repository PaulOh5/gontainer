package containerinit

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// maskedUnits 는 컨테이너 안에서 성립하지 않는 systemd 유닛들이다.
//
// 마스킹하지 않으면 부팅이 실패 상태로 끝나거나 아예 끝나지 않는다.
var maskedUnits = []struct {
	Name string
	Why  string
}{
	{"sys-kernel-config.mount", "configfs 는 user namespace 안에서 마운트할 수 없다"},
	{"sys-kernel-debug.mount", "debugfs 는 user namespace 안에서 마운트할 수 없다"},
	{"sys-kernel-tracing.mount", "tracefs 는 user namespace 안에서 마운트할 수 없다"},
	{"systemd-remount-fs.service", "컨테이너의 루트는 호스트가 관리한다. 다시 마운트할 대상이 없다"},
	{"systemd-networkd-wait-online.service",
		"eth0 을 gontainer 가 직접 설정하므로 networkd 는 그것을 관리 대상으로 보지 않는다. " +
			"영원히 온라인이 되기를 기다리며 부팅이 끝나지 않는다"},
	{"proc-sys-fs-binfmt_misc.automount", "binfmt_misc 는 컨테이너에서 지원되지 않는다"},
}

// maskRuntimeDir 은 유닛을 마스킹할 곳이다.
//
// /etc 가 아니라 /run 을 쓰는 이유가 두 가지다. 첫째, /run 은 우리가 올린
// tmpfs 라 컨테이너마다 독립적이고 이미지를 오염시키지 않는다. 둘째, systemd 의
// 유닛 검색 경로에서 /run 이 /usr/lib 보다 우선한다.
const maskRuntimeDir = "/run/systemd/system"

// looksLikeSystemd 는 실행할 명령이 systemd 인지 어림한다.
//
// 마스킹은 systemd 에게만 의미가 있다. /bin/sh 를 실행하는 컨테이너에까지
// 마스킹 파일을 만들 이유가 없다.
func looksLikeSystemd(path string) bool {
	base := filepath.Base(path)
	return base == "systemd" || base == "init"
}

// maskSystemdUnits 는 컨테이너에서 동작할 수 없는 유닛을 마스킹한다.
//
// 마스킹은 유닛 파일을 /dev/null 로 향하는 심볼릭 링크로 덮는 것이다. systemd 는
// 그것을 보고 "이 유닛은 존재하지 않는다" 로 취급하며, 의존하는 다른 유닛도
// 그 의존을 조용히 건너뛴다.
//
// /run 이 마운트된 뒤, systemd 를 exec 하기 전에 호출해야 한다.
func maskSystemdUnits(trace func(string, ...any)) error {
	if err := os.MkdirAll(maskRuntimeDir, 0o755); err != nil {
		return fmt.Errorf("%s 생성: %w", maskRuntimeDir, err)
	}
	var names []string
	for _, u := range maskedUnits {
		link := filepath.Join(maskRuntimeDir, u.Name)
		if err := os.Symlink("/dev/null", link); err != nil && !os.IsExist(err) {
			return fmt.Errorf("%s 마스킹: %w", u.Name, err)
		}
		names = append(names, u.Name)
	}
	trace("systemd 유닛 %d 개 마스킹: %s", len(names), strings.Join(names, ", "))
	return nil
}
