package largeoutput

import (
	"strings"
	"testing"
)

func TestLargeOutput(t *testing.T) { t.Log(strings.Repeat("x", 2<<20)) }
func TestLaterPass(t *testing.T)   {}
