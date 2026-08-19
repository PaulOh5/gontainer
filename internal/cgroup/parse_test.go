package cgroup

import "testing"

func TestParseBytes(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"512M", "536870912", false},
		{"512m", "536870912", false},
		{"512MB", "536870912", false},
		{"1G", "1073741824", false},
		{"1GiB", "1073741824", false},
		{"1024", "1024", false},
		{"max", "max", false},
		{"", "max", false},
		{"0", "", true},
		{"-1M", "", true},
		{"많이", "", true},
	}
	for _, c := range cases {
		got, err := parseBytes(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("parseBytes(%q) = %q, 에러를 기대했음", c.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseBytes(%q) 에러: %v", c.in, err)
		} else if got != c.want {
			t.Errorf("parseBytes(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestParseCPU(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"50%", "50000 100000", false},
		{"100%", "100000 100000", false},
		{"1.5", "150000 100000", false},
		{"2", "200000 100000", false},
		{"max", "max 100000", false},
		{"", "max 100000", false},
		{"0%", "", true},
		{"0.5%", "", true}, // quota 500us < 최소 1000us
		{"빠르게", "", true},
	}
	for _, c := range cases {
		got, err := parseCPU(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("parseCPU(%q) = %q, 에러를 기대했음", c.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseCPU(%q) 에러: %v", c.in, err)
		} else if got != c.want {
			t.Errorf("parseCPU(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
