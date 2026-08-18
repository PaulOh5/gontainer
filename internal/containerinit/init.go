// Package containerinit 는 자식 프로세스 쪽에서 도는 코드를 담는다.
//
// 중요: 이 패키지의 코드만 자식 컨텍스트에서 실행된다. 나머지 internal/* 패키지는
// 전부 부모(호스트) 쪽이다. 이 경계를 흐리면 어떤 코드가 어느 namespace 에서
// 도는지 알 수 없게 되어 디버깅이 사실상 불가능해진다.
//
// 자식이 실행되는 시점의 상태:
//   - clone(2) 로 새 namespace 들이 이미 만들어져 있다.
//   - 하지만 uid_map 은 아직 안 써졌을 수 있다. 부모가 써주기를 기다려야 한다.
//     (매핑 전에는 uid/gid 가 전부 65534 nobody 로 보인다.)
//   - 따라서 부모와의 동기화 파이프에서 신호를 받은 뒤에 작업을 시작한다.
package containerinit

import "fmt"

// Subcommand 는 gontainer 가 자기 자신을 컨테이너의 첫 프로세스로 re-exec 할 때
// 쓰는 숨은 argv[1] 이다. 사용자가 직접 호출할 일은 없다.
const Subcommand = "__init"

// Run 은 자식 컨텍스트의 진입점이다.
func Run(args []string) error {
	return fmt.Errorf("컨테이너 init 은 아직 구현되지 않았습니다 (Stage 1에서 구현)")
}
