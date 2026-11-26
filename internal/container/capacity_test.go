package container

import (
	"math"
	"testing"
)

func TestParseMemory(t *testing.T) {
	cases := map[string]int64{
		"512Mi": 512 << 20,
		"2Gi":   2 << 30,
		"1g":    1 << 30,
		"256m":  256 << 20,
		"1GB":   1 << 30,
		"2048":  2048,
	}
	for in, want := range cases {
		got, err := ParseMemory(in)
		if err != nil {
			t.Errorf("%s: 应能解析: %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("%s: 得到 %d，期望 %d", in, got, want)
		}
	}
	for _, bad := range []string{"", "abc", "3Xi"} {
		if _, err := ParseMemory(bad); err == nil {
			t.Errorf("%q 应当报错", bad)
		}
	}
}

func TestFormatMemoryRoundTrip(t *testing.T) {
	for _, in := range []int64{512 << 20, 2 << 30, 1 << 20} {
		s := FormatMemory(in)
		back, err := ParseMemory(s)
		if err != nil {
			t.Errorf("FormatMemory(%d)=%q 无法解析回来: %v", in, s, err)
			continue
		}
		// 只保证量级一致（格式化会丢精度）。
		if back < in/2 || back > in*2 {
			t.Errorf("往返差异过大: %d -> %q -> %d", in, s, back)
		}
	}
}

func TestCapacityBudget(t *testing.T) {
	memTotal := int64(8) << 30
	host := Capacity{CPUs: 12, MemBytes: memTotal}
	b := host.Budget(0.4)
	if math.Abs(b.CPUs-4.8) > 1e-9 {
		t.Errorf("CPU 预算应为 4.8，实际 %v", b.CPUs)
	}
	wantMem := int64(float64(memTotal) * 0.4)
	if b.MemBytes != wantMem {
		t.Errorf("内存预算不对: %d", b.MemBytes)
	}

	// 非法比例回落到 0.4。
	if got := host.Budget(0); math.Abs(got.CPUs-4.8) > 1e-9 {
		t.Errorf("比例非法时应回落到 0.4，实际 %v", got.CPUs)
	}
	if got := host.Budget(2); math.Abs(got.CPUs-4.8) > 1e-9 {
		t.Errorf("比例 >1 时应回落到 0.4，实际 %v", got.CPUs)
	}
}

func TestHumanBytes(t *testing.T) {
	cases := map[int64]string{
		512:        "512B",
		2048:       "2KiB",
		3 << 20:    "3MiB",
		2 << 30:    "2.00GiB",
		7993511936: "7.44GiB",
	}
	for in, want := range cases {
		if got := HumanBytes(in); got != want {
			t.Errorf("HumanBytes(%d)=%q，期望 %q", in, got, want)
		}
	}
}

func TestShellQuote(t *testing.T) {
	cases := map[string]string{
		"/src":   `'/src'`,
		"/a b/c": `'/a b/c'`,
		"/it's":  `'/it'\''s'`,
	}
	for in, want := range cases {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q)=%q，期望 %q", in, got, want)
		}
	}
}
