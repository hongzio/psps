package isolation

import (
	"strings"
	"testing"
)

func TestDiskBytes(t *testing.T) {
	for in, want := range map[string]int64{"": 0, "0": 0, "4G": 4 << 30, "100G": 100 << 30, "1T": 1 << 40, "1.5T": 3 << 39, "102400M": 100 << 30} {
		if got, err := DiskBytes(in); err != nil || got != want {
			t.Errorf("DiskBytes(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"3G", "8", "100", "lots", "-1G", "65T", "4096M "} {
		if _, err := DiskBytes(bad); err == nil {
			t.Errorf("DiskBytes(%q) was taken", bad)
		}
	}
}

const gb = int64(1) << 30

func TestShrinkProblem(t *testing.T) {
	for _, c := range []struct {
		name                           string
		want, used, least, moved, free int64
		problem                        string
	}{
		{"room to spare", 100 * gb, 10 * gb, 27 * gb, 5 * gb, 90 * gb, ""},
		{"Mac not known", 100 * gb, 10 * gb, 27 * gb, 5 * gb, -1, ""},
		// What it holds must leave a tenth free, or it is full at once.
		{"too full", 10 * gb, 9*gb + 1, 5 * gb, 0, 90 * gb, "too much for 10G"},
		{"resize2fs's least", 20 * gb, 9 * gb, 27 * gb, 0, 90 * gb, "no smaller than 27G"},
		// What is moved is held twice until the shrink lets go of it.
		{"Mac too full", 100 * gb, 10 * gb, 27 * gb, 50 * gb, 54 * gb, "moves about 50G"},
		{"Mac just enough", 100 * gb, 10 * gb, 27 * gb, 50 * gb, 55 * gb, ""},
	} {
		err := shrinkProblem(c.want, c.used, c.least, c.moved, c.free)
		switch {
		case c.problem == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.problem != "" && (err == nil || !strings.Contains(err.Error(), c.problem)):
			t.Errorf("%s: %v, want %q", c.name, err, c.problem)
		}
	}
}
