// Package network 는 컨테이너에 네트워크를 붙인다.
//
// 이 패키지는 부모(호스트 root) 컨텍스트에서만 쓰인다. 자식은 자기 network
// namespace 안에 갇혀 있어서 veth 를 만들 수도, 브리지에 붙일 수도 없다.
//
// 구성:
//
//	호스트                              컨테이너 (net namespace)
//	┌─────────────────┐
//	│  gontbr0        │ 10.123.0.1/24
//	│    │            │
//	│  gv-<n> ────────┼──── eth0  10.123.0.<n>/24
//	└─────────────────┘        default via 10.123.0.1
//	   eth0 (물리) ── NAT(MASQUERADE) ──> 외부
package network

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	// BridgeName 은 gontainer 전용 브리지다. 기존 브리지(incusbr0, docker0)를
	// 재사용하지 않는 이유는 자원이 섞이지 않아 정리가 깔끔하기 때문이다.
	BridgeName = "gontbr0"

	// Subnet 은 컨테이너 대역이다.
	//
	// 설계 문서는 10.100.0.0/24 였으나 이 호스트에서 WireGuard 인터페이스가
	// 이미 쓰고 있어 옮겼다. 대역 충돌은 조용히 라우팅을 망가뜨리므로 하드코딩
	// 전에 반드시 확인해야 한다.
	Subnet    = "10.123.0.0/24"
	GatewayIP = "10.123.0.1"
	prefixLen = 24

	// leaseDir 은 IP 할당 상태를 기록하는 곳이다. 컨테이너가 여러 개일 때
	// 같은 주소를 두 번 내주지 않기 위한 것이다.
	leaseDir = "/var/lib/gontainer/net/leases"

	// hostFirst, hostLast 는 컨테이너에게 내줄 마지막 옥텟 범위다.
	// 1 은 게이트웨이, 255 는 브로드캐스트다.
	hostFirst = 2
	hostLast  = 254
)

// Config 는 컨테이너 하나에 배정된 네트워크다.
type Config struct {
	Name     string // 컨테이너 이름
	Octet    int    // 마지막 옥텟
	IP       string // 10.123.0.<octet>
	HostVeth string // 호스트 쪽 veth 이름
	TempPeer string // 생성 직후 컨테이너 쪽 끝의 임시 이름
	PeerName string // netns 로 옮긴 뒤 바꿀 최종 이름
}

// CIDR 은 컨테이너 인터페이스에 설정할 주소다.
func (c Config) CIDR() string { return fmt.Sprintf("%s/%d", c.IP, prefixLen) }

// Setup 은 브리지를 준비하고 컨테이너용 veth 를 만든다.
//
// 이 시점에는 아직 컨테이너 쪽 끝을 netns 로 옮기지 않는다. 자식 프로세스가
// 있어야 옮길 수 있기 때문이다. Attach 가 그 일을 한다.
func Setup(name string) (*Config, error) {
	if err := ensureBridge(); err != nil {
		return nil, err
	}

	octet, err := allocate(name)
	if err != nil {
		return nil, err
	}

	cfg := &Config{
		Name:  name,
		Octet: octet,
		IP:    fmt.Sprintf("10.123.0.%d", octet),
		// 인터페이스 이름은 15자를 넘을 수 없다(IFNAMSIZ=16, NUL 포함).
		// 컨테이너 이름을 쓰면 길이 제한에 걸리므로 옥텟으로 짓는다.
		// 옥텟은 lease 로 유일성이 보장된다.
		HostVeth: fmt.Sprintf("gv-%d", octet),
		// veth 는 생성 시점에 양쪽 끝이 모두 호스트 netns 에 존재한다. 그래서
		// 최종 이름인 eth0 을 바로 쓰면 호스트의 물리 eth0 과 충돌해 EEXIST 다.
		// 임시 이름으로 만들고, netns 로 옮긴 뒤 이름을 바꾼다.
		TempPeer: fmt.Sprintf("gvc-%d", octet),
		PeerName: "eth0",
	}

	// 남아 있을 수 있는 같은 이름의 veth 를 먼저 치운다.
	deleteLink(cfg.HostVeth)
	deleteLink(cfg.TempPeer)

	// veth 는 항상 쌍으로 만들어진다. 한쪽에 들어간 패킷이 다른 쪽으로 나오는
	// 가상 케이블이며, 한쪽을 다른 namespace 로 옮기면 그 경계를 잇는 통로가 된다.
	if err := createVethPair(cfg.HostVeth, cfg.TempPeer, BridgeName); err != nil {
		release(octet)
		return nil, err
	}
	return cfg, nil
}

// Attach 는 veth 의 한쪽 끝을 컨테이너의 network namespace 로 옮기고 설정한다.
//
// 자식이 동기화 파이프에서 대기하는 동안 부모가 호출한다. 자식이 pivot_root 를
// 하기 전에 끝나야 하는 것은 아니지만, 자식이 네트워크를 쓰기 시작하기 전에는
// 끝나 있어야 한다.
//
// 설정을 컨테이너 안이 아니라 부모에서 하는 이유는 두 가지다. 첫째, 자식은
// pivot_root 이후 이미지 안의 ip 명령에 의존하게 되어 이미지 구성에 좌우된다.
// 둘째, 호스트 root 는 자손 user namespace 에 대한 권한을 갖고 있어 nsenter 로
// 들어가 설정할 수 있다.
func Attach(cfg *Config, pid int) error {
	if err := moveToNetns(cfg.TempPeer, pid); err != nil {
		return err
	}
	return configureInNetns(pid, cfg)
}

// Teardown 은 veth 와 IP 할당을 정리한다.
//
// veth 는 쌍 중 하나만 지우면 나머지도 함께 사라진다. 컨테이너가 죽으면
// network namespace 와 함께 컨테이너 쪽 끝이 사라지므로 대개 호스트 쪽도
// 자동으로 없어지지만, 실패 경로를 위해 명시적으로 지운다.
func Teardown(cfg *Config) error {
	if cfg == nil {
		return nil
	}
	deleteLink(cfg.HostVeth)
	deleteLink(cfg.TempPeer)
	return release(cfg.Octet)
}

// run 은 외부 명령을 실행한다. netlink 로 교체하고 남은 유일한 사용처는
// iptables 다. NAT 는 netfilter 소관이라 netlink 로 다룰 수 없다.
func run(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		return fmt.Errorf("%s %s: %w (%s)", name, strings.Join(args, " "), err, msg)
	}
	return nil
}

// allocate 는 비어 있는 마지막 옥텟을 하나 잡는다.
//
// lease 파일을 O_EXCL 로 만드는 것으로 경합을 막는다. 동시에 두 컨테이너가
// 같은 옥텟을 노려도 하나만 성공한다.
func allocate(name string) (int, error) {
	if err := os.MkdirAll(leaseDir, 0o755); err != nil {
		return 0, fmt.Errorf("lease 디렉터리: %w", err)
	}
	for o := hostFirst; o <= hostLast; o++ {
		p := filepath.Join(leaseDir, fmt.Sprint(o))
		f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			if os.IsExist(err) {
				continue
			}
			return 0, fmt.Errorf("lease 생성(%s): %w", p, err)
		}
		_, _ = f.WriteString(name + "\n")
		f.Close()
		return o, nil
	}
	return 0, fmt.Errorf("%s 에 남은 주소가 없습니다", Subnet)
}

func release(octet int) error {
	err := os.Remove(filepath.Join(leaseDir, fmt.Sprint(octet)))
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("lease 해제(%d): %w", octet, err)
	}
	return nil
}

// hostIP 는 브리지 주소를 CIDR 로 돌려준다.
func hostIP() string { return fmt.Sprintf("%s/%d", GatewayIP, prefixLen) }

// ensureBridge 는 브리지가 없으면 만들고 주소와 NAT 를 설정한다. 멱등이다.
func ensureBridge() error {
	if err := createBridge(BridgeName); err != nil {
		return err
	}
	if err := setBridgeAddr(BridgeName, hostIP()); err != nil {
		return err
	}
	if err := enableForwarding(); err != nil {
		return err
	}
	return ensureNAT()
}

// enableForwarding 은 커널의 IPv4 포워딩을 켠다.
//
// 이것이 꺼져 있으면 커널은 자기 앞으로 오지 않은 패킷을 그냥 버린다.
// 브리지에서 물리 인터페이스로 넘어가는 경로 자체가 성립하지 않는다.
func enableForwarding() error {
	const p = "/proc/sys/net/ipv4/ip_forward"
	b, err := os.ReadFile(p)
	if err != nil {
		return fmt.Errorf("ip_forward 확인: %w", err)
	}
	if strings.TrimSpace(string(b)) == "1" {
		return nil
	}
	if err := os.WriteFile(p, []byte("1"), 0o644); err != nil {
		return fmt.Errorf("ip_forward 활성화: %w", err)
	}
	return nil
}

// ensureNAT 는 컨테이너 대역의 출발 주소를 호스트 주소로 바꾸는 규칙을 넣는다.
//
// 컨테이너의 10.123.0.x 는 외부 네트워크에서 존재하지 않는 주소다. 그대로
// 내보내면 응답이 돌아올 곳이 없다. MASQUERADE 는 나가는 패킷의 출발지를
// 나가는 인터페이스의 주소로 바꾸고, 돌아온 응답을 원래 컨테이너로 되돌린다.
//
// -C 로 먼저 확인하고 없을 때만 넣어 멱등성을 유지한다. 확인 없이 -A 만
// 반복하면 실행할 때마다 같은 규칙이 쌓인다.
func ensureNAT() error {
	rule := []string{"POSTROUTING", "-s", Subnet, "!", "-o", BridgeName, "-j", "MASQUERADE"}
	check := append([]string{"-t", "nat", "-C"}, rule...)
	if err := run("iptables", check...); err == nil {
		return nil // 이미 있다
	}
	add := append([]string{"-t", "nat", "-A"}, rule...)
	if err := run("iptables", add...); err != nil {
		return fmt.Errorf("NAT 규칙 추가: %w", err)
	}
	return nil
}
