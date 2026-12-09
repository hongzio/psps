package isolation

import (
	"reflect"
	"testing"

	"github.com/hongzio/psps/internal/krun"
	"github.com/hongzio/psps/internal/vmexec"
)

// The Mac's folders show each file as the agent's own, so a writable one is
// writable by it (measured: with the Mac's owner enforced, uid 1000 was
// refused every write); psps's own init directory keeps libkrun's default,
// and so does an image whose shim does not mount them nosuid.
func TestKrunSharesShowTheMacsFoldersAsTheAgents(t *testing.T) {
	mounts := []Mount{
		{Source: "/Users/u/notes", Target: "/shared/notes", ReadOnly: true},
		{Source: "/Volumes/T7/data", Target: "/shared/data"},
	}
	shares, in := krunShares("/vm/init", mounts, true)
	want := []krun.Share{
		{Tag: vmexec.InitTag, Path: "/vm/init", ReadOnly: true},
		{Tag: "share0", Path: "/Users/u/notes", ReadOnly: true, AsCaller: true},
		{Tag: "share1", Path: "/Volumes/T7/data", AsCaller: true},
	}
	if !reflect.DeepEqual(shares, want) {
		t.Fatalf("shares %+v", shares)
	}
	wantIn := []vmexec.InitShare{{Tag: "share0", Dir: "/shared/notes", ReadOnly: true}, {Tag: "share1", Dir: "/shared/data"}}
	if !reflect.DeepEqual(in, wantIn) {
		t.Fatalf("init %+v", in)
	}
	if shares, in = krunShares("/vm/init", nil, true); len(shares) != 1 || in != nil {
		t.Fatalf("no mounts: %+v %+v", shares, in)
	}
	shares, _ = krunShares("/vm/init", mounts, false)
	for _, s := range shares {
		if s.AsCaller {
			t.Fatalf("an older image's share shows files as the agent's: %+v", s)
		}
	}
}
