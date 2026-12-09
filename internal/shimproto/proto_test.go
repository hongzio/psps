package shimproto

import (
	"strconv"
	"testing"
)

func TestAtLeastComparesVersionsAsNumbers(t *testing.T) {
	for _, c := range []struct {
		v, want string
		ok      bool
	}{
		{"8", "8", true},
		{"9", "8", true},
		{"10", "9", true}, // as text, "10" < "9"
		{"9", "10", false},
		{"7", "8", false},
		{"", "2", false},
		{"x", "2", false},
		{"8", "x", false},
	} {
		if got := AtLeast(c.v, c.want); got != c.ok {
			t.Errorf("AtLeast(%q, %q) = %v", c.v, c.want, got)
		}
	}
}

// Every version the daemon asks for is a number, and this shim's is at
// least each of them.
func TestTheVersionsAreNumbersThisShimMeets(t *testing.T) {
	wants := []string{ProxiesVersion, ForwardsVersion, SkillsVersion, RenameVersion, SharesVersion}
	for _, port := range []int{3000, 3030, 3031, 3999} {
		wants = append(wants, PortVersion(port))
	}
	if _, err := strconv.Atoi(Version); err != nil {
		t.Fatalf("Version %q", Version)
	}
	for _, w := range wants {
		if _, err := strconv.Atoi(w); err != nil || !AtLeast(Version, w) {
			t.Errorf("version %q: %v, or this shim (%s) is older", w, err, Version)
		}
	}
}
