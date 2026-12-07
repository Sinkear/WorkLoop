package resource

import "testing"

func TestOpenWithoutDirIsNoop(t *testing.T) {
	b, err := Open("", 256, 50)
	if err != nil {
		t.Fatalf("Open empty dir: %v", err)
	}
	if b != nil {
		t.Fatalf("Open empty dir returned a budget: %+v", b)
	}
	if b.FD() != 0 {
		t.Fatalf("nil budget FD = %d", b.FD())
	}
	if err := b.Close(); err != nil {
		t.Fatalf("nil budget Close: %v", err)
	}
}

func TestOpenRejectsNonCgroupDirectory(t *testing.T) {
	if _, err := Open(t.TempDir(), 64, 10); err == nil {
		t.Fatal("a plain directory must not be accepted as a cgroup")
	}
}
