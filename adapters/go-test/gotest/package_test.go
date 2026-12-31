package gotest

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/saphan-ai/test-studio/adapters/go-test/reporter"
)

func TestPackageRunMatchesIndividualResultsWithOneProcessPerPackage(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	wrapper := filepath.Join(dir, "go")
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> '"+log+"'\nexec '"+goBin+"' \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	base := Runner{GoBin: wrapper, Packages: []string{"./testdata/twotests", "./testdata/sample"}, Dir: "..", Environ: os.Environ()}
	items, err := base.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{}
	for _, it := range items {
		want[it.Package+"."+it.Name] = base.Run(context.Background(), it, nil).Result
	}
	if err := os.WriteFile(log, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < len(items); {
		j := i + 1
		for j < len(items) && items[j].Package == items[i].Package {
			j++
		}
		got := base.RunPackage(context.Background(), items[i:j], nil)
		for _, it := range items[i:j] {
			key := it.Package + "." + it.Name
			if got[it.Name].Result != want[key] {
				t.Errorf("%s: got %s, want %s", key, got[it.Name].Result, want[key])
			}
		}
		i = j
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(calls), "test -json"); n != 2 {
		t.Errorf("go test processes = %d, want 2: %s", n, calls)
	}
}

func TestPackageRunClassifiesFailSkipAndPanic(t *testing.T) {
	r := Runner{Packages: []string{"./testdata/mixed"}, Dir: "..", Environ: os.Environ()}
	items, err := r.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := r.RunPackage(context.Background(), items, nil)
	want := map[string]string{"TestFails": reporter.ResultFail, "TestSkips": reporter.ResultSkip, "TestPanics": reporter.ResultError}
	for _, it := range items {
		if got[it.Name].Result != want[it.Name] {
			t.Errorf("%s: got %s, want %s", it.Name, got[it.Name].Result, want[it.Name])
		}
		if it.Name == "TestPanics" && !strings.Contains(got[it.Name].Output, "panic: deliberate panic") {
			t.Errorf("panic output missing from log evidence: %q", got[it.Name].Output)
		}
	}
}

func TestPackageRunRerunsTestsThatNeverStarted(t *testing.T) {
	cases := []struct {
		pkg  string
		args []string
	}{
		{"./testdata/crashfirst", nil},
		{"./testdata/exitfirst", nil},
		{"./testdata/timeoutfirst", []string{"-timeout=1s"}},
		{"./testdata/mixed", []string{"-failfast"}},
	}
	for _, tc := range cases {
		t.Run(tc.pkg+strings.Join(tc.args, "_"), func(t *testing.T) {
			r := Runner{Packages: []string{tc.pkg}, GoArgs: tc.args, Dir: "..", Environ: os.Environ()}
			items, err := r.List(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			got := r.RunPackage(context.Background(), items, nil)
			for _, it := range items {
				want := r.Run(context.Background(), it, nil)
				if got[it.Name].Result != want.Result {
					t.Errorf("%s: package=%s, individual=%s; package failure=%q", it.Name, got[it.Name].Result, want.Result, got[it.Name].Failure)
				}
			}
		})
	}
}

func TestPackageRunBoundsEachTestsOutput(t *testing.T) {
	r := Runner{Packages: []string{"./testdata/largeoutput"}, Dir: "..", Environ: os.Environ()}
	items, err := r.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := r.RunPackage(context.Background(), items, nil)
	large := got["TestLargeOutput"]
	if large.Result != reporter.ResultPass {
		t.Errorf("large test result = %s", large.Result)
	}
	if len(large.Output) > maxPackageOutputBytes {
		t.Errorf("kept %d bytes, limit %d", len(large.Output), maxPackageOutputBytes)
	}
	if !strings.Contains(large.Output, outputTruncated) {
		t.Errorf("missing truncation marker; output length=%d", len(large.Output))
	}
	if got["TestLaterPass"].Result != reporter.ResultPass {
		t.Errorf("later test result = %s", got["TestLaterPass"].Result)
	}
}
