package dependent

import "testing"

func TestSum(t *testing.T) {
	if got := Sum(); got != 2 {
		t.Fatalf("Sum() = %d, want 2", got)
	}
}
