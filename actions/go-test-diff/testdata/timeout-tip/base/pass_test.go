package demo

import "testing"

func TestPass(t *testing.T) {
	if 2+2 != 4 {
		t.Fatalf("math is broken")
	}
}
