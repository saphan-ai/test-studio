package mixed

import "testing"

func TestFails(t *testing.T) { t.Fatal("deliberate failure") }

func TestSkips(t *testing.T) { t.Skip("deliberate skip") }

func TestPanics(t *testing.T) { panic("deliberate panic") }
