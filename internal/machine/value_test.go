package machine

import "testing"

func TestValue(t *testing.T) {
	for _, tc := range []struct {
		epoch       int64
		slots, free int
		arch, want  string
	}{
		{1796916768, 3, 2, "arm64", "1796916768 3 2 arm64"},
		{100, 2, 0, "amd64", "100 2 0 amd64"},
		{100, 2, 5, "arm64", "100 2 2 arm64"},
		{100, 9, 9, "arm64", "100 8 8 arm64"},
		{100, 2, -1, "amd64", "100 2 0 amd64"},
		{999_999_999_999, 8, 8, "arm64", "999999999999 8 8 arm64"},
	} {
		v, ok := Value(tc.epoch, tc.slots, tc.free, tc.arch)
		if !ok || v != tc.want {
			t.Errorf("Value(%d, %d, %d, %q) = %q, %v; want %q", tc.epoch, tc.slots, tc.free, tc.arch, v, ok, tc.want)
		}
		if _, _, _, _, ok := ParseValue(v); !ok {
			t.Errorf("ParseValue(%q) refuses what Value wrote", v)
		}
	}
	for _, tc := range []struct {
		epoch       int64
		slots, free int
		arch        string
	}{
		{-1, 2, 0, "arm64"}, {1_000_000_000_000, 2, 0, "arm64"}, {100, 0, 0, "arm64"},
		{100, 2, 0, ""}, {100, 2, 0, "x64"}, {100, 2, 0, "ARM64"}, {100, 2, 0, "arm64 "},
	} {
		if v, ok := Value(tc.epoch, tc.slots, tc.free, tc.arch); ok {
			t.Errorf("Value(%d, %d, %d, %q) = %q, want a refusal", tc.epoch, tc.slots, tc.free, tc.arch, v)
		}
	}
}

func TestParseValue(t *testing.T) {
	epoch, slots, free, arch, ok := ParseValue("1796916768 3 2 arm64")
	if !ok || epoch != 1796916768 || slots != 3 || free != 2 || arch != "arm64" {
		t.Fatalf("ParseValue = %d %d %d %q %v", epoch, slots, free, arch, ok)
	}
	if _, _, _, arch, ok := ParseValue("0 8 0 amd64"); !ok || arch != "amd64" {
		t.Fatalf("ParseValue(\"0 8 0 amd64\") = %q, %v", arch, ok)
	}
	for _, v := range []string{
		"1 3 2", "1 3", "1 3 2 arm64 ", "1 3 2 arm64\n", "1 3 2 ARM64", "1 3 2 x64", "1 3 2 X64",
		" 1 3 2 arm64", "1  3 2 arm64", "1 0 0 arm64", "1 9 0 arm64", "1 3 9 arm64", "-1 3 2 arm64",
		"1234567890123 3 2 arm64", "1 3 2 arm64 arm64", "", "1\n3 2 arm64",
	} {
		if _, _, _, _, ok := ParseValue(v); ok {
			t.Errorf("ParseValue(%q) accepted it", v)
		}
	}
}
