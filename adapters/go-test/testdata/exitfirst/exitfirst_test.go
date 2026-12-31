package exitfirst

import (
	"os"
	"testing"
)

func TestExit(t *testing.T) { os.Exit(1) }
func TestPass(t *testing.T) {}
func TestSkip(t *testing.T) { t.Skip("deliberate skip") }
func TestFail(t *testing.T) { t.Fatal("deliberate failure") }
