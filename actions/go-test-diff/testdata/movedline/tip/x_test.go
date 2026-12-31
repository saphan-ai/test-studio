package movedline

import "testing"

// a comment pushes the assertion down one line
func TestX(t *testing.T) {
	t.Fatalf("boom")
}
