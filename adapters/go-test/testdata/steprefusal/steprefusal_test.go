package steprefusal

import (
	"os"
	"testing"
)

func TestAccepted(t *testing.T) {}

func TestRefused(t *testing.T) {
	if err := os.WriteFile(os.Getenv("REFUSED_TEST_MARKER"), []byte("ran"), 0o600); err != nil {
		t.Fatal(err)
	}
}
