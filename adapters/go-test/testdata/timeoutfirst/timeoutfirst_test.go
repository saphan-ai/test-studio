package timeoutfirst

import (
	"testing"
	"time"
)

func TestTimeout(t *testing.T) { time.Sleep(2 * time.Second) }
func TestPass(t *testing.T)    {}
func TestSkip(t *testing.T)    { t.Skip("deliberate skip") }
func TestFail(t *testing.T)    { t.Fatal("deliberate failure") }
