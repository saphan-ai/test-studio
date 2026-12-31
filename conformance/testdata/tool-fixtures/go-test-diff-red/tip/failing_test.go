package ok

import "testing"

func TestAdd(t *testing.T) {
	if 2+2 != 4 {
		t.Fatalf("math is broken")
	}
}

func TestSubtractFails(t *testing.T) {
	if 5-3 != 1 {
		t.Fatalf("5-3 = %d, want 1", 5-3)
	}
}
