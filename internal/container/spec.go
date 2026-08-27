// Package container 는 컨테이너 하나의 생명주기를 다룬다.
//
// 이 패키지는 부모(호스트 root) 컨텍스트에서 실행된다. 자식 쪽 코드는
// internal/containerinit 에 있다.
package container

import (
	"io"
	"path/filepath"
	"time"

	"github.com/baro/gontainer/internal/cgroup"
)

// DefaultStopTimeout 은 종료 시그널 전달 후 SIGKILL 로 승격하기까지의 유예다.
//
// Stage 4 에서는 3초 고정이었다. 그때는 PID 1 이 sleep 같은 단일 프로세스라
// 3초면 충분했다. system container 는 다르다 — systemd 가 서비스 수십 개를
// 순서대로 정지시켜야 하고, 부팅 직후일수록 오래 걸린다(실측: 부팅 3초 시점에
// 종료가 3.6초, 15초 시점에는 0.7초).
//
// Docker 의 기본값과 같은 10초로 잡는다. systemd 자신의
// DefaultTimeoutStopSec 는 90초이므로 이보다도 짧다.
const DefaultStopTimeout = 10 * time.Second

// consoleDrainTimeout 은 컨테이너 종료 후 pty 에 남은 출력을 기다리는 시간이다.
const consoleDrainTimeout = 300 * time.Millisecond

// Spec 은 컨테이너를 어떻게 띄울지 기술한다.
type Spec struct {
	Name    string   `json:"name"`
	Rootfs  string   `json:"rootfs"`
	Command []string `json:"command"` // 비어 있으면 /sbin/init

	Hostname string `json:"hostname,omitempty"`
	Memory   string `json:"memory,omitempty"`
	Pids     string `json:"pids,omitempty"`
	CPU      string `json:"cpu,omitempty"`

	// NoOverlay 를 켜면 이미지에 직접 마운트한다 (Stage 8 까지의 동작).
	// 컨테이너의 쓰기가 이미지에 그대로 남으므로 비교 학습용이다.
	NoOverlay bool `json:"no_overlay,omitempty"`

	NoNet     bool `json:"no_net,omitempty"`
	NoConsole bool `json:"no_console,omitempty"`
	UseInit   bool `json:"use_init,omitempty"`
	Quiet     bool `json:"quiet,omitempty"`

	StopTimeout time.Duration `json:"stop_timeout"`

	// ConsoleOut 은 컨테이너 콘솔 출력을 흘려보낼 곳이다.
	// 포그라운드에서는 os.Stdout, 백그라운드에서는 로그 파일이 된다.
	// JSON 으로 넘어가지 않으므로 호출자가 직접 채운다.
	ConsoleOut io.Writer `json:"-"`
}

// Limits 는 cgroup 에 넘길 형태로 변환한다.
func (s *Spec) Limits() cgroup.Limits {
	return cgroup.Limits{Memory: s.Memory, Pids: s.Pids, CPU: s.CPU}
}

// Target 은 실제로 실행할 명령이다. 비어 있으면 이미지의 init 을 띄운다 —
// 그것이 system container 의 기본 동작이다.
func (s *Spec) Target() []string {
	if len(s.Command) > 0 {
		return s.Command
	}
	return []string{"/sbin/init"}
}

// HostnameOrName 은 지정된 hostname 이 없으면 컨테이너 이름을 쓴다.
func (s *Spec) HostnameOrName() string {
	if s.Hostname != "" {
		return s.Hostname
	}
	return s.Name
}

// AbsRootfs 는 rootfs 의 절대 경로다.
func (s *Spec) AbsRootfs() (string, error) {
	if s.Rootfs == "" {
		return "", nil
	}
	return filepath.Abs(s.Rootfs)
}

// Result 는 컨테이너가 어떻게 끝났는지다.
type Result struct {
	// ExitCode 는 셸 관례에 맞춘 종료 코드다. 시그널로 죽었으면 128+시그널이다.
	ExitCode int
	// Signal 은 시그널로 죽은 경우 그 시그널이다. 아니면 0 이다.
	Signal int
	// OOMKills 는 메모리 상한 초과로 죽은 프로세스 수다.
	OOMKills int
	// MemoryPeak 은 사용한 최대 메모리(바이트)다.
	MemoryPeak int64
}
