package main

import (
	"math"
	"path/filepath"
	"strings"
	"testing"
)

func TestCPUProfileTopUnits(t *testing.T) {
	cases := []struct {
		file string
		want float64
	}{
		{"pprof-top-unit-ns.txt", 0.002},
		{"pprof-top-unit-us.txt", 0.0005},
		{"pprof-top-unit-ms.txt", 0.1},
		{"pprof-top-unit-s.txt", 1.55},
		{"pprof-top-unit-hrs.txt", 7200},
		{"pprof-top-zero-total.txt", 0},
	}
	for _, c := range cases {
		got, err := readCPUProfileTop(data(c.file))
		if err != nil {
			t.Fatalf("%s: %v", c.file, err)
		}
		if math.Abs(got-c.want) > 1e-12 {
			t.Fatalf("%s: cpu seconds = %g, want %g", c.file, got, c.want)
		}
	}
}

func TestCPUProfileTopRefusals(t *testing.T) {
	cases := []struct {
		file string
		want string
	}{
		{"pprof-top-no-total.txt", "Total samples"},
		{"pprof-top-two-totals.txt", "two"},
		{"pprof-top-unknown-unit.txt", "min"},
		{"pprof-top-not-cpu.txt", "cpu"},
		{"pprof-top-negative.txt", "negative"},
		{"pprof-top-nan.txt", "finite"},
	}
	for _, c := range cases {
		path := data(c.file)
		_, err := readCPUProfileTop(path)
		if err == nil {
			t.Fatalf("%s: accepted, want an input error", c.file)
		}
		msg := err.Error()
		if !strings.Contains(msg, filepath.Base(path)) && !strings.Contains(msg, path) {
			t.Fatalf("%s: error does not name the file: %v", c.file, err)
		}
		if !strings.Contains(strings.ToLower(msg), strings.ToLower(c.want)) {
			t.Fatalf("%s: error %q does not name %q", c.file, msg, c.want)
		}
	}
}
