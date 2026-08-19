package cgroup

import (
	"fmt"
	"strconv"
	"strings"
)

// parseBytes 는 "512M" 같은 표기를 cgroup 이 받는 바이트 문자열로 바꾼다.
//
// cgroup v2 의 제한 파일은 바이트 단위 정수 또는 리터럴 "max" 만 받는다.
func parseBytes(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" || strings.EqualFold(s, "max") {
		return "max", nil
	}

	// "B" / "iB" 접미사를 먼저 뗀다. 단위 문자를 마지막 글자로 판별하므로
	// 512MB 처럼 뒤에 B 가 붙어 있으면 단위를 못 찾는다.
	num := s
	for _, suffix := range []string{"iB", "ib", "B", "b"} {
		if trimmed, ok := strings.CutSuffix(num, suffix); ok {
			num = trimmed
			break
		}
	}
	if num == "" {
		return "", fmt.Errorf("바이트 크기로 해석할 수 없습니다 (예: 512M, 1G, max)")
	}

	mult := int64(1)
	switch last := num[len(num)-1]; last {
	case 'K', 'k':
		mult, num = 1<<10, num[:len(num)-1]
	case 'M', 'm':
		mult, num = 1<<20, num[:len(num)-1]
	case 'G', 'g':
		mult, num = 1<<30, num[:len(num)-1]
	case 'T', 't':
		mult, num = 1<<40, num[:len(num)-1]
	}

	v, err := strconv.ParseInt(strings.TrimSpace(num), 10, 64)
	if err != nil {
		return "", fmt.Errorf("바이트 크기로 해석할 수 없습니다 (예: 512M, 1G, max)")
	}
	if v <= 0 {
		return "", fmt.Errorf("0 보다 커야 합니다")
	}
	return strconv.FormatInt(v*mult, 10), nil
}

// cpuPeriod 는 cpu.max 의 기본 기간이다 (마이크로초). 100ms.
const cpuPeriod = 100000

// parseCPU 는 "50%" 또는 "1.5" 를 cpu.max 형식으로 바꾼다.
//
// cpu.max 는 "<quota> <period>" 두 값을 공백으로 구분해 받는다.
// 기간마다 quota 마이크로초만큼만 CPU 를 쓸 수 있다는 뜻이다.
// "1.5" 는 코어 1.5 개분, 즉 150% 다.
func parseCPU(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" || strings.EqualFold(s, "max") {
		return "max " + strconv.Itoa(cpuPeriod), nil
	}

	ratio := 0.0
	if pct, ok := strings.CutSuffix(s, "%"); ok {
		v, err := strconv.ParseFloat(strings.TrimSpace(pct), 64)
		if err != nil {
			return "", fmt.Errorf("백분율로 해석할 수 없습니다 (예: 50%%)")
		}
		ratio = v / 100
	} else {
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return "", fmt.Errorf("코어 수 또는 백분율로 해석할 수 없습니다 (예: 1.5, 50%%, max)")
		}
		ratio = v
	}
	if ratio <= 0 {
		return "", fmt.Errorf("0 보다 커야 합니다")
	}

	quota := int64(ratio * cpuPeriod)
	if quota < 1000 {
		// 커널이 받는 최소 quota 는 1000us 다. 그 아래는 EINVAL 이 난다.
		return "", fmt.Errorf("너무 작습니다 (최소 1%%)")
	}
	return fmt.Sprintf("%d %d", quota, cpuPeriod), nil
}
