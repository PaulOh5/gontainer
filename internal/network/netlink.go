package network

import (
	"fmt"
	"net"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
)

// 이 파일은 network.go 의 ip 명령 호출을 netlink 로 대체한 구현이다.
//
// 차이:
//
//   - ip 명령은 매번 프로세스를 띄우고 결과를 문자열로 받는다. 실패하면
//     "RTNETLINK answers: File exists" 같은 문장을 파싱해야 원인을 안다.
//     netlink 는 커널과 직접 대화하며 errno 를 그대로 돌려준다.
//   - 다른 network namespace 안에서 설정할 때 ip 는 nsenter 로 프로세스를
//     하나 더 띄워야 했다. netlink 는 그 namespace 에 묶인 핸들을 만들어
//     같은 프로세스 안에서 조작한다. 스레드의 namespace 를 바꾸지 않으므로
//     Go 런타임과 충돌하지 않는다.
//   - 다만 NAT 규칙은 netfilter 소관이라 netlink 로 다룰 수 없다.
//     iptables 호출은 그대로 남는다.

// createBridge 는 브리지 인터페이스를 만든다. 이미 있으면 아무것도 하지 않는다.
func createBridge(name string) error {
	if _, err := netlink.LinkByName(name); err == nil {
		return nil
	}
	br := &netlink.Bridge{LinkAttrs: netlink.LinkAttrs{Name: name}}
	if err := netlink.LinkAdd(br); err != nil {
		return fmt.Errorf("브리지 %s 생성: %w", name, err)
	}
	return nil
}

// setBridgeAddr 는 브리지에 주소를 설정하고 활성화한다.
func setBridgeAddr(name, cidr string) error {
	link, err := netlink.LinkByName(name)
	if err != nil {
		return fmt.Errorf("브리지 %s 조회: %w", name, err)
	}
	addr, err := netlink.ParseAddr(cidr)
	if err != nil {
		return fmt.Errorf("주소 %s 해석: %w", cidr, err)
	}
	// AddrReplace 는 같은 주소가 이미 있어도 성공한다. AddrAdd 는 EEXIST 다.
	if err := netlink.AddrReplace(link, addr); err != nil {
		return fmt.Errorf("브리지 주소 설정: %w", err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return fmt.Errorf("브리지 활성화: %w", err)
	}
	return nil
}

// deleteLink 는 인터페이스를 지운다. 없으면 조용히 넘어간다.
func deleteLink(name string) {
	if link, err := netlink.LinkByName(name); err == nil {
		_ = netlink.LinkDel(link)
	}
}

// createVethPair 는 veth 쌍을 만들고 호스트 쪽을 브리지에 붙인다.
func createVethPair(hostName, peerName, bridge string) error {
	veth := &netlink.Veth{
		LinkAttrs: netlink.LinkAttrs{Name: hostName},
		PeerName:  peerName,
	}
	if err := netlink.LinkAdd(veth); err != nil {
		return fmt.Errorf("veth 쌍 생성(%s <-> %s): %w", hostName, peerName, err)
	}

	br, err := netlink.LinkByName(bridge)
	if err != nil {
		deleteLink(hostName)
		return fmt.Errorf("브리지 %s 조회: %w", bridge, err)
	}
	host, err := netlink.LinkByName(hostName)
	if err != nil {
		deleteLink(hostName)
		return fmt.Errorf("veth %s 조회: %w", hostName, err)
	}
	if err := netlink.LinkSetMaster(host, br); err != nil {
		deleteLink(hostName)
		return fmt.Errorf("veth 를 브리지에 연결: %w", err)
	}
	if err := netlink.LinkSetUp(host); err != nil {
		deleteLink(hostName)
		return fmt.Errorf("veth 활성화: %w", err)
	}
	return nil
}

// moveToNetns 는 인터페이스를 pid 의 network namespace 로 옮긴다.
func moveToNetns(name string, pid int) error {
	link, err := netlink.LinkByName(name)
	if err != nil {
		return fmt.Errorf("veth %s 조회: %w", name, err)
	}
	if err := netlink.LinkSetNsPid(link, pid); err != nil {
		return fmt.Errorf("veth 를 netns %d 로 이동: %w", pid, err)
	}
	return nil
}

// configureInNetns 는 컨테이너의 network namespace 안에서 인터페이스를 설정한다.
//
// netlink.NewHandleAt 은 그 namespace 에 묶인 핸들을 만든다. 호출하는 스레드의
// namespace 는 바뀌지 않으므로, 스레드를 고정하거나 되돌릴 필요가 없다.
// Go 런타임이 goroutine 을 임의의 스레드로 옮겨도 안전하다.
func configureInNetns(pid int, cfg *Config) error {
	nsh, err := netns.GetFromPid(pid)
	if err != nil {
		return fmt.Errorf("netns %d 열기: %w", pid, err)
	}
	defer nsh.Close()

	h, err := netlink.NewHandleAt(nsh)
	if err != nil {
		return fmt.Errorf("netns %d 핸들 생성: %w", pid, err)
	}
	defer h.Close()

	// 이 namespace 안에서는 eth0 이라는 이름이 비어 있다. 호스트의 물리 eth0 과
	// 이름이 같아도 다른 namespace 라 충돌하지 않는다.
	peer, err := h.LinkByName(cfg.TempPeer)
	if err != nil {
		return fmt.Errorf("%s 조회: %w", cfg.TempPeer, err)
	}
	if err := h.LinkSetName(peer, cfg.PeerName); err != nil {
		return fmt.Errorf("%s -> %s 이름 변경: %w", cfg.TempPeer, cfg.PeerName, err)
	}

	// lo 는 만들어져 있지만 down 이다. 올리지 않으면 127.0.0.1 조차 통하지 않는다.
	lo, err := h.LinkByName("lo")
	if err != nil {
		return fmt.Errorf("lo 조회: %w", err)
	}
	if err := h.LinkSetUp(lo); err != nil {
		return fmt.Errorf("lo 활성화: %w", err)
	}

	// 이름을 바꿨으므로 다시 조회한다.
	eth, err := h.LinkByName(cfg.PeerName)
	if err != nil {
		return fmt.Errorf("%s 재조회: %w", cfg.PeerName, err)
	}
	addr, err := netlink.ParseAddr(cfg.CIDR())
	if err != nil {
		return fmt.Errorf("주소 %s 해석: %w", cfg.CIDR(), err)
	}
	if err := h.AddrAdd(eth, addr); err != nil {
		return fmt.Errorf("%s 주소 설정: %w", cfg.PeerName, err)
	}
	if err := h.LinkSetUp(eth); err != nil {
		return fmt.Errorf("%s 활성화: %w", cfg.PeerName, err)
	}

	// 기본 경로. Dst 가 nil 이면 default 를 뜻한다.
	// 인터페이스를 올린 뒤여야 한다 — down 상태에서는 경로를 넣을 수 없다.
	if err := h.RouteAdd(&netlink.Route{
		LinkIndex: eth.Attrs().Index,
		Gw:        net.ParseIP(GatewayIP),
	}); err != nil {
		return fmt.Errorf("기본 경로 설정: %w", err)
	}
	return nil
}
