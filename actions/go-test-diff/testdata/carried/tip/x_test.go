package demo

import (
	"testing"
	"time"
)

func TestX(t *testing.T) {
	start := time.Now()
	dir := t.TempDir()
	t.Fatalf("boom at %s after %s", dir, time.Since(start))
}
