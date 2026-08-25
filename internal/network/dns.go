package network

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// fallbackNameservers 는 호스트에서 업스트림을 찾지 못했을 때 쓴다.
var fallbackNameservers = []string{"1.1.1.1", "8.8.8.8"}

// hostResolvSources 는 호스트의 DNS 설정을 찾을 곳들이다. 앞에서부터 시도한다.
//
// /etc/resolv.conf 를 먼저 보지 않는 이유가 있다. systemd-resolved 를 쓰는
// 호스트에서 그 파일은 127.0.0.53 (로컬 스텁) 을 가리킨다. 컨테이너는 자기
// network namespace 안에 있어 호스트의 127.0.0.53 에 닿을 수 없으므로 그대로
// 복사하면 이름 해석이 통째로 실패한다. 실제 업스트림은 아래 파일에 있다.
var hostResolvSources = []string{
	"/run/systemd/resolve/resolv.conf",
	"/etc/resolv.conf",
}

// WriteResolvConf 는 컨테이너가 쓸 resolv.conf 를 만들고 그 경로를 돌려준다.
//
// 이미지 안의 /etc/resolv.conf 를 고치지 않는다. 이미지는 여러 컨테이너가
// 공유하므로 거기에 쓰면 서로를 덮어쓴다. 대신 컨테이너별 파일을 만들어
// 자식이 bind mount 로 덮어씌운다.
// trace 로 어떤 서버를 쓰게 됐는지, 왜 폴백했는지 알린다. 이름 해석 실패는
// 원인이 잘 드러나지 않는 종류의 고장이라 결정 과정을 남겨두는 편이 낫다.
func WriteResolvConf(stateDir string, trace func(string, ...any)) (string, error) {
	servers, err := hostNameservers()
	if err != nil {
		trace("경고: 호스트 DNS 설정을 읽지 못했습니다 (%v)", err)
	}
	if len(servers) == 0 {
		trace("호스트에서 업스트림 DNS 를 찾지 못해 폴백을 씁니다: %v", fallbackNameservers)
		servers = fallbackNameservers
	}

	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return "", fmt.Errorf("상태 디렉터리: %w", err)
	}
	path := filepath.Join(stateDir, "resolv.conf")

	var b strings.Builder
	b.WriteString("# gontainer 가 생성했습니다\n")
	for _, s := range servers {
		fmt.Fprintf(&b, "nameserver %s\n", s)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		return "", fmt.Errorf("resolv.conf 생성: %w", err)
	}
	return path, nil
}

// hostNameservers 는 호스트의 실제 업스트림 DNS 주소를 찾는다.
// 루프백 주소는 건너뛴다 — 컨테이너의 network namespace 에서는 닿지 않는다.
//
// 후보 파일이 없는 것은 정상이므로 조용히 다음으로 넘어간다. 반면 파일이
// 있는데 읽다가 실패한 것은 알려야 한다 — 그 경우 조용히 폴백하면 DNS 가
// 엉뚱한 서버를 가리키게 되고 원인을 찾기 어렵다.
func hostNameservers() ([]string, error) {
	var firstErr error
	for _, src := range hostResolvSources {
		ns, err := parseNameservers(src)
		if err != nil {
			if !os.IsNotExist(err) && firstErr == nil {
				firstErr = err
			}
			continue
		}
		if len(ns) > 0 {
			return ns, nil
		}
	}
	return nil, firstErr
}

func parseNameservers(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 || fields[0] != "nameserver" {
			continue
		}
		addr := fields[1]
		if strings.HasPrefix(addr, "127.") || addr == "::1" {
			continue // 컨테이너에서는 호스트의 루프백에 닿을 수 없다
		}
		out = append(out, addr)
	}
	// Scan 이 false 를 돌려주는 이유는 EOF 와 오류 두 가지다. 구분하지 않으면
	// 읽다 만 결과를 정상인 것처럼 쓰게 된다.
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("%s 읽기: %w", path, err)
	}
	return out, nil
}
