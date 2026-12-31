package main

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
)

// readCPUProfileTop reads the text that `go tool pprof -top` printed and
// returns the CPU seconds from the Total samples line. A missing line, two
// of them, an unknown unit, a sample type that is not CPU time, or a
// negative or non-finite number is an error that names the file.
func readCPUProfileTop(path string) (float64, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("cannot read %s: %w", path, err)
	}

	sampleType := ""
	var totals []string
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, "Type: ") {
			sampleType = strings.TrimSpace(strings.TrimPrefix(line, "Type: "))
		}
		if i := strings.Index(line, "Total samples = "); i >= 0 {
			totals = append(totals, strings.TrimSpace(line[i+len("Total samples = "):]))
		}
	}
	if sampleType != "cpu" {
		if sampleType == "" {
			return 0, fmt.Errorf("%s: sample type is missing; want cpu", path)
		}
		return 0, fmt.Errorf("%s: sample type %q is not CPU time", path, sampleType)
	}
	if len(totals) == 0 {
		return 0, fmt.Errorf("%s: no Total samples line", path)
	}
	if len(totals) > 1 {
		return 0, fmt.Errorf("%s: two Total samples lines", path)
	}
	return parseTotalSamples(path, totals[0])
}

func parseTotalSamples(path, rest string) (float64, error) {
	token := rest
	if i := strings.IndexByte(rest, ' '); i >= 0 {
		token = rest[:i]
	}
	if token == "" {
		return 0, fmt.Errorf("%s: Total samples value is missing", path)
	}
	if token == "0" {
		return 0, nil
	}

	lower := strings.ToLower(token)
	if strings.Contains(lower, "nan") || strings.Contains(lower, "inf") {
		return 0, fmt.Errorf("%s: Total samples %q is not a finite number", path, token)
	}

	i := 0
	if token[0] == '+' || token[0] == '-' {
		i++
	}
	for i < len(token) && ((token[i] >= '0' && token[i] <= '9') || token[i] == '.') {
		i++
	}
	numStr, unit := token[:i], token[i:]
	if numStr == "" || numStr == "+" || numStr == "-" || unit == "" {
		return 0, fmt.Errorf("%s: Total samples %q is not a number with a known unit", path, token)
	}
	val, err := strconv.ParseFloat(numStr, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: Total samples %q is not a number", path, token)
	}
	if math.IsNaN(val) || math.IsInf(val, 0) {
		return 0, fmt.Errorf("%s: Total samples %q is not a finite number", path, token)
	}
	if val < 0 {
		return 0, fmt.Errorf("%s: Total samples %q is negative", path, token)
	}
	scale, ok := unitSeconds(unit)
	if !ok {
		return 0, fmt.Errorf("%s: Total samples unit %q is not known", path, unit)
	}
	seconds := val * scale
	if math.IsNaN(seconds) || math.IsInf(seconds, 0) {
		return 0, fmt.Errorf("%s: Total samples %q is not a finite number", path, token)
	}
	return seconds, nil
}

// unitSeconds converts a unit `go tool pprof -top` prints for CPU time.
// Canonical names come from measurement.ScaledLabel: ns, us, ms, s, hrs.
func unitSeconds(unit string) (float64, bool) {
	switch unit {
	case "ns":
		return 1e-9, true
	case "us":
		return 1e-6, true
	case "ms":
		return 1e-3, true
	case "s":
		return 1, true
	case "hrs":
		return 3600, true
	}
	return 0, false
}
