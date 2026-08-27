// Package state 는 실행 중인 컨테이너의 정보를 디스크에 남기고 되찾는다.
//
// 컨테이너를 띄운 프로세스와 나중에 exec/stop 하는 프로세스는 서로 다른
// 프로세스다. 둘 사이를 잇는 유일한 수단이 이 파일이다.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"time"
)

// Root 는 컨테이너별 상태가 모이는 곳이다.
const Root = "/var/lib/gontainer"

// ErrNotFound 는 그런 이름의 컨테이너가 없다는 뜻이다.
var ErrNotFound = errors.New("컨테이너를 찾을 수 없습니다")

// State 는 실행 중인 컨테이너 하나를 가리키는 정보다.
type State struct {
	Name    string   `json:"name"`
	Pid     int      `json:"pid"` // 호스트에서 본 컨테이너 PID 1
	Command []string `json:"command"`
	Rootfs  string   `json:"rootfs"`

	// PidNSInode 는 컨테이너 pid namespace 의 inode 번호다.
	//
	// Pid 만으로는 살아있는지 판단할 수 없다. pid 는 재사용되므로, 컨테이너가
	// 죽은 뒤 같은 번호를 다른 프로세스가 받으면 살아있는 것으로 오인한다.
	// namespace inode 는 그 namespace 가 사라지면 다시 쓰이지 않으므로,
	// 함께 대조하면 확실하다.
	PidNSInode uint64 `json:"pid_ns_inode"`

	// SupervisorPid 는 컨테이너를 붙잡고 있는 관리 프로세스다.
	//
	// 컨테이너 PID 1 이 죽는 것과 자원(cgroup, veth, lease)이 정리되는 것은
	// 다른 시점이다. 정리는 관리 프로세스가 하고, 그것이 끝나야 비로소 컨테이너가
	// 완전히 사라진 것이다. stop 이 이 프로세스를 기다린다.
	SupervisorPid int `json:"supervisor_pid,omitempty"`

	IP        string    `json:"ip,omitempty"`
	HostVeth  string    `json:"host_veth,omitempty"`
	Cgroup    string    `json:"cgroup"`
	LogPath   string    `json:"log_path,omitempty"`
	StartedAt time.Time `json:"started_at"`
}

// Dir 은 컨테이너의 상태 디렉터리다. resolv.conf 같은 것도 여기 놓인다.
func Dir(name string) string { return filepath.Join(Root, name) }

func statePath(name string) string { return filepath.Join(Dir(name), "state.json") }

// Save 는 상태를 기록한다.
//
// 임시 파일에 쓴 뒤 이름을 바꾼다. rename 은 원자적이라, 읽는 쪽이 절반만
// 쓰인 파일을 보는 일이 없다.
func Save(s *State) error {
	if err := os.MkdirAll(Dir(s.Name), 0o755); err != nil {
		return fmt.Errorf("상태 디렉터리: %w", err)
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("상태 직렬화: %w", err)
	}
	tmp := statePath(s.Name) + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return fmt.Errorf("상태 기록: %w", err)
	}
	if err := os.Rename(tmp, statePath(s.Name)); err != nil {
		return fmt.Errorf("상태 반영: %w", err)
	}
	return nil
}

// Load 는 이름으로 상태를 읽는다.
func Load(name string) (*State, error) {
	b, err := os.ReadFile(statePath(name))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, name)
		}
		return nil, fmt.Errorf("상태 읽기(%s): %w", name, err)
	}
	var s State
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("상태 해석(%s): %w", name, err)
	}
	return &s, nil
}

// Remove 는 상태 파일을 지운다. 디렉터리는 남긴다 — 로그가 들어 있을 수 있다.
func Remove(name string) error {
	if err := os.Remove(statePath(name)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("상태 삭제(%s): %w", name, err)
	}
	return nil
}

// RemoveAll 은 컨테이너의 상태 디렉터리를 통째로 지운다.
func RemoveAll(name string) error {
	if err := os.RemoveAll(Dir(name)); err != nil {
		return fmt.Errorf("상태 디렉터리 삭제(%s): %w", name, err)
	}
	return nil
}

// List 는 기록된 모든 컨테이너를 이름순으로 돌려준다.
func List() ([]*State, error) {
	entries, err := os.ReadDir(Root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("상태 목록: %w", err)
	}
	var out []*State
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		s, err := Load(e.Name())
		if err != nil {
			continue // 상태 파일이 없는 디렉터리(images 등)는 건너뛴다
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Alive 는 컨테이너가 아직 살아 있는지 확인한다.
//
// pid 존재 확인만으로는 부족하다. pid 는 재사용되므로 죽은 컨테이너의 번호를
// 다른 프로세스가 물려받았을 수 있다. 그 프로세스의 pid namespace inode 가
// 기록된 것과 같은지까지 봐야 확실하다.
func (s *State) Alive() bool {
	if s.Pid <= 0 {
		return false
	}
	ino, err := pidNSInode(s.Pid)
	if err != nil {
		return false
	}
	return ino == s.PidNSInode
}

// Status 는 사람이 읽을 상태 문자열이다.
func (s *State) Status() string {
	if s.Alive() {
		return "RUNNING"
	}
	return "STOPPED"
}

// PidNSInode 는 프로세스의 pid namespace inode 번호를 읽는다.
func PidNSInode(pid int) (uint64, error) { return pidNSInode(pid) }

// SupervisorAlive 는 관리 프로세스가 아직 도는지 본다.
//
// 여기서는 pid namespace 대조를 하지 않는다. 관리 프로세스는 호스트의 pid
// namespace 에 있어 대조할 것이 없고, 정리가 끝났는지만 알면 되기 때문이다.
func (s *State) SupervisorAlive() bool {
	if s.SupervisorPid <= 0 {
		return false
	}
	return syscall.Kill(s.SupervisorPid, 0) == nil
}

func pidNSInode(pid int) (uint64, error) {
	var st syscall.Stat_t
	if err := syscall.Stat(fmt.Sprintf("/proc/%d/ns/pid", pid), &st); err != nil {
		return 0, err
	}
	return st.Ino, nil
}
