package crashfirst

import "testing"

func TestCrash(t *testing.T) { panic("deliberate panic") }
func TestPass(t *testing.T)  {}
func TestSkip(t *testing.T)  { t.Skip("deliberate skip") }
func TestFail(t *testing.T)  { t.Fatal("deliberate failure") }
