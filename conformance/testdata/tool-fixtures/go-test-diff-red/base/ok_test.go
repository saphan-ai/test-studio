package ok

import "testing"

func TestAdd(t *testing.T) {
	if 2+2 != 4 {
		t.Fatalf("math is broken")
	}
}
