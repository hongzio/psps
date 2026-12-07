package proxy

import (
	"testing"
	"time"
)

// A new rate applies from now on: what is left carries over, capped at the
// new burst, and a change neither refills the bucket nor empties it.
func TestSetRateKeepsWhatIsLeft(t *testing.T) {
	now := time.Unix(0, 0)
	b := NewTokenBucket(60*10, 10, func() time.Time { return now })
	for i := 0; i < 7; i++ {
		b.Allow()
	}
	// 3 left; a burst of 2 caps them.
	b.SetRate(60*2, 2)
	for i, want := range []bool{true, true, false} {
		if ok, _ := b.Allow(); ok != want {
			t.Fatalf("call %d after lowering: %v", i, ok)
		}
	}
	// Raising it does not refill what was spent.
	b.SetRate(60*10, 10)
	if ok, wait := b.Allow(); ok || wait != 100*time.Millisecond {
		t.Fatalf("after raising: %v, wait %v", ok, wait)
	}
	now = now.Add(time.Second)
	for i := 0; i < 10; i++ {
		if ok, _ := b.Allow(); !ok {
			t.Fatalf("a second later, call %d refused", i)
		}
	}
}
