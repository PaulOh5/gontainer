// Package cgroup 은 cgroup v2 로 컨테이너의 자원 사용량을 제한한다.
//
// namespace 가 "무엇을 볼 수 있나" 라면 cgroup 은 "얼마나 쓸 수 있나" 다.
// 완전히 다른 커널 서브시스템이며 격리와는 직교한다.
//
// 이 패키지는 부모(호스트) 컨텍스트에서만 쓰인다.
package cgroup

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// Root 는 cgroup v2 통합 계층의 마운트 지점이다.
	// v1 은 컨트롤러마다 별도 트리였지만 v2 는 하나뿐이다.
	Root = "/sys/fs/cgroup"

	// ParentName 은 gontainer 가 만드는 컨테이너들의 공통 부모다.
	//
	// 컨테이너를 루트 바로 아래 두지 않고 한 단계 넣는 이유는 no-internal-process
	// 규칙 때문이다. cgroup v2 에서는 한 cgroup 이 프로세스와 활성화된 subtree
	// 컨트롤러를 동시에 가질 수 없다(루트만 예외). 따라서 컨트롤러를 자식에게
	// 위임하는 중간 노드와, 프로세스가 실제로 들어가는 리프를 분리해야 한다.
	//
	//	/sys/fs/cgroup/gontainer/          <- 컨트롤러 위임만. 프로세스 없음
	//	/sys/fs/cgroup/gontainer/<name>/   <- 프로세스가 여기 들어간다
	ParentName = "gontainer"
)

// controllers 는 컨테이너 cgroup 에서 쓸 컨트롤러다.
// 부모의 cgroup.subtree_control 에 켜야 자식이 memory.max 같은 파일을 갖는다.
var controllers = []string{"memory", "pids", "cpu"}

// Limits 는 사람이 읽는 형식의 제한값이다. 빈 문자열은 "제한 없음" 이다.
type Limits struct {
	Memory string // "512M", "1G", "max"
	Pids   string // "100", "max"
	CPU    string // "50%", "1.5", "max"
}

// IsZero 는 아무 제한도 지정되지 않았는지 알려준다.
func (l Limits) IsZero() bool { return l.Memory == "" && l.Pids == "" && l.CPU == "" }

// Group 은 컨테이너 하나에 대응하는 리프 cgroup 이다.
type Group struct {
	Path string   // /sys/fs/cgroup/gontainer/<name>
	dir  *os.File // CLONE_INTO_CGROUP 에 넘길 디렉터리 fd
}

// Create 는 리프 cgroup 을 만들고 제한을 적용한다.
// 호출자는 Remove 로 정리해야 한다.
func Create(name string, l Limits) (*Group, error) {
	if err := checkV2(); err != nil {
		return nil, err
	}

	parent := filepath.Join(Root, ParentName)
	if err := os.Mkdir(parent, 0o755); err != nil && !os.IsExist(err) {
		return nil, fmt.Errorf("부모 cgroup 생성(%s): %w", parent, err)
	}

	// 컨트롤러를 자식에게 위임한다. 이걸 하지 않으면 자식 디렉터리에
	// memory.max 같은 파일이 아예 생기지 않는다.
	if err := enableControllers(parent); err != nil {
		return nil, err
	}

	path := filepath.Join(parent, name)
	if err := os.Mkdir(path, 0o755); err != nil {
		if os.IsExist(err) {
			return nil, fmt.Errorf("cgroup 이 이미 존재합니다: %s (같은 이름의 컨테이너가 실행 중일 수 있음)", path)
		}
		return nil, fmt.Errorf("cgroup 생성(%s): %w", path, err)
	}

	g := &Group{Path: path}
	if err := g.applyLimits(l); err != nil {
		_ = g.Remove()
		return nil, err
	}

	// CLONE_INTO_CGROUP 은 cgroup 디렉터리의 fd 를 받는다.
	dir, err := os.Open(path)
	if err != nil {
		_ = g.Remove()
		return nil, fmt.Errorf("cgroup 디렉터리 열기: %w", err)
	}
	g.dir = dir
	return g, nil
}

// FD 는 SysProcAttr.CgroupFD 에 넘길 파일 디스크립터다.
func (g *Group) FD() int { return int(g.dir.Fd()) }

// Remove 는 cgroup 을 정리한다.
//
// cgroup 은 안에 프로세스가 남아 있으면 rmdir 이 EBUSY 다. 컨테이너가 정상
// 종료했다면 비어 있지만, 자식이 남긴 고아 프로세스가 있을 수 있다.
// 그럴 때는 cgroup.kill 로 전부 정리한 뒤 다시 시도한다.
//
// cgroup.kill 은 cgroup v2 가 제공하는 기능으로, 하위까지 포함해 그 안의 모든
// 프로세스에 SIGKILL 을 보낸다. pid 를 하나씩 읽어 죽이는 것과 달리 경합이 없다
// — 읽는 사이에 fork 된 프로세스를 놓치지 않는다.
func (g *Group) Remove() error {
	if g.dir != nil {
		g.dir.Close()
		g.dir = nil
	}

	err := os.Remove(g.Path)
	if err == nil || os.IsNotExist(err) {
		return nil
	}

	if killErr := os.WriteFile(filepath.Join(g.Path, "cgroup.kill"), []byte("1"), 0o644); killErr != nil {
		return fmt.Errorf("cgroup 정리(%s): %w (cgroup.kill 도 실패: %v)", g.Path, err, killErr)
	}
	// SIGKILL 이 반영되기를 잠깐 기다린다.
	for i := 0; i < 50; i++ {
		time.Sleep(10 * time.Millisecond)
		if err = os.Remove(g.Path); err == nil || os.IsNotExist(err) {
			return nil
		}
	}
	return fmt.Errorf("cgroup 정리(%s): %w", g.Path, err)
}

// OOMKills 는 이 cgroup 에서 커널이 OOM 으로 죽인 프로세스 수를 돌려준다.
// memory.events 는 프로세스가 죽은 뒤에도 남아 있어 사후 확인에 쓸 수 있다.
func (g *Group) OOMKills() int {
	b, err := os.ReadFile(filepath.Join(g.Path, "memory.events"))
	if err != nil {
		return -1
	}
	for _, line := range strings.Split(string(b), "\n") {
		if after, ok := strings.CutPrefix(line, "oom_kill "); ok {
			var n int
			if _, err := fmt.Sscanf(after, "%d", &n); err == nil {
				return n
			}
		}
	}
	return -1
}

// MemoryPeak 는 이 cgroup 이 사용한 최대 메모리를 바이트로 돌려준다.
func (g *Group) MemoryPeak() int64 {
	b, err := os.ReadFile(filepath.Join(g.Path, "memory.peak"))
	if err != nil {
		return -1
	}
	var n int64
	if _, err := fmt.Sscanf(strings.TrimSpace(string(b)), "%d", &n); err != nil {
		return -1
	}
	return n
}

func (g *Group) applyLimits(l Limits) error {
	if l.Memory != "" {
		v, err := parseBytes(l.Memory)
		if err != nil {
			return fmt.Errorf("--memory %q: %w", l.Memory, err)
		}
		if err := g.write("memory.max", v); err != nil {
			return err
		}
		// swap 까지 열어두면 memory.max 를 넘겨도 OOM 이 안 나고 스왑으로 샌다.
		// 제한의 의미를 분명히 하려면 함께 막아야 한다.
		if err := g.write("memory.swap.max", "0"); err != nil {
			return err
		}
	}
	if l.Pids != "" {
		if err := g.write("pids.max", strings.TrimSpace(l.Pids)); err != nil {
			return err
		}
	}
	if l.CPU != "" {
		v, err := parseCPU(l.CPU)
		if err != nil {
			return fmt.Errorf("--cpu %q: %w", l.CPU, err)
		}
		if err := g.write("cpu.max", v); err != nil {
			return err
		}
	}
	return nil
}

func (g *Group) write(file, value string) error {
	p := filepath.Join(g.Path, file)
	if err := os.WriteFile(p, []byte(value), 0o644); err != nil {
		return fmt.Errorf("%s <- %q: %w", p, value, err)
	}
	return nil
}

func checkV2() error {
	// cgroup v2 는 루트에 cgroup.controllers 가 있다. v1 에는 없다.
	if _, err := os.Stat(filepath.Join(Root, "cgroup.controllers")); err != nil {
		return fmt.Errorf("cgroup v2 통합 계층을 찾을 수 없습니다 (%s): %w", Root, err)
	}
	return nil
}

// enableControllers 는 부모의 subtree_control 에 컨트롤러를 켠다.
//
// 이미 켜져 있는 것을 다시 쓰면 그대로 성공하므로 멱등이다. 다만 부모 자신이
// 그 컨트롤러를 가지고 있어야 자식에게 위임할 수 있다 — 즉 조부모의
// subtree_control 에도 켜져 있어야 한다.
func enableControllers(dir string) error {
	avail, err := os.ReadFile(filepath.Join(dir, "cgroup.controllers"))
	if err != nil {
		return fmt.Errorf("사용 가능한 컨트롤러 확인: %w", err)
	}
	have := strings.Fields(string(avail))

	var missing, add []string
	for _, c := range controllers {
		if slicesContains(have, c) {
			add = append(add, "+"+c)
		} else {
			missing = append(missing, c)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%s 에서 컨트롤러를 쓸 수 없습니다: %s "+
			"(상위 cgroup 의 cgroup.subtree_control 에 켜져 있어야 합니다)",
			dir, strings.Join(missing, " "))
	}

	p := filepath.Join(dir, "cgroup.subtree_control")
	if err := os.WriteFile(p, []byte(strings.Join(add, " ")), 0o644); err != nil {
		return fmt.Errorf("컨트롤러 위임(%s <- %q): %w", p, strings.Join(add, " "), err)
	}
	return nil
}

func slicesContains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}
