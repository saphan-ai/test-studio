package harness_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/saphan-ai/test-studio/conformance/internal/checks"
	"github.com/saphan-ai/test-studio/conformance/internal/harness"
	"github.com/saphan-ai/test-studio/conformance/internal/sampleadapter"
	"github.com/saphan-ai/test-studio/conformance/internal/schemas"
	"github.com/saphan-ai/test-studio/conformance/internal/stubs"
)

// runMockEndpoints runs the sample adapter in process with --mock-endpoints set to asked.
func runMockEndpoints(t *testing.T, mode stubs.Mode, asked bool, mutant string) harness.Report {
	t.Helper()
	dir, err := schemas.FindSpecDir("", ".")
	if err != nil {
		t.Fatal(err)
	}
	hosts := &harness.MemoryHosts{}
	cmd := []string{"sample-adapter", "--project", projectFile()}
	if mutant != "" {
		cmd = append(cmd, "--mutant", mutant)
	}
	rep, err := harness.Run(context.Background(), harness.Config{
		Command: cmd, Mode: mode, Items: sampleItems, SpecDir: dir, MockEndpoints: asked,
		Hosts: hosts, Launcher: inProcess{rt: hosts.RoundTripper()}, WorkDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func isMockCall(c stubs.Call) bool {
	return c.Service == stubs.ServiceWorld && strings.HasPrefix(c.Path, "/mock/")
}

func TestSampleAdapterHandsOnMockEndpoints(t *testing.T) {
	t.Parallel()
	for _, mode := range []stubs.Mode{stubs.ModeStandalone, stubs.ModeLeg} {
		t.Run(string(mode), func(t *testing.T) {
			rep := runMockEndpoints(t, mode, true, "")
			if rep.Exit != harness.ExitPass || len(failedIDs(rep)) != 0 || len(rep.Results) != 16 || rep.Results[15].ID != checks.IDMockEndpoints {
				t.Fatalf("exit %d, red %v, %d checks; want 16 passing, %s last\n%s", rep.Exit, failedIDs(rep), len(rep.Results), checks.IDMockEndpoints, strings.Join(rep.Lines, "\n"))
			}
		})
	}
}

func TestMockAddressCannotBeGuessed(t *testing.T) {
	t.Parallel()
	address := func() string {
		calls := runMockEndpoints(t, stubs.ModeStandalone, true, "").Calls
		i := slices.IndexFunc(calls, isMockCall)
		if i < 0 {
			t.Fatal("no request reached a mock")
		}
		return calls[i].Path
	}
	if first, second := address(), address(); first == second {
		t.Errorf("two runs gave the mock the same address %s", first)
	}
}

func TestMockEndpointsMutantsTurnOnlyTheirCheckRed(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		mutant string
		mode   stubs.Mode
		says   string
	}{
		{sampleadapter.MutantEndpointsNotHandedOn, stubs.ModeStandalone, "none arrived"},
		{sampleadapter.MutantEndpointsInherited, stubs.ModeLeg, "inherited"},
	} {
		t.Run(c.mutant, func(t *testing.T) {
			rep := runMockEndpoints(t, c.mode, true, c.mutant)
			if got := failedIDs(rep); rep.Exit != harness.ExitFail || !slices.Equal(got, []string{checks.IDMockEndpoints}) || !strings.Contains(rep.Results[15].Measured, c.says) {
				t.Fatalf("exit %d, red %v; want only %s red, saying %q\n%s", rep.Exit, got, checks.IDMockEndpoints, c.says, strings.Join(rep.Lines, "\n"))
			}
			unasked := runMockEndpoints(t, c.mode, false, c.mutant)
			if unasked.Exit != harness.ExitPass || len(unasked.Results) != 15 || len(failedIDs(unasked)) != 0 {
				t.Fatalf("without the flag: exit %d, %d checks, red %v; want 15 passing", unasked.Exit, len(unasked.Results), failedIDs(unasked))
			}
		})
	}
}

// A mutant that controls a mock directly stays red under the flag. In a leg its request also
// breaks the new check, which allows no request under a mock's address there.
func TestMockControlStaysRedWhenEndpointsAreAsked(t *testing.T) {
	t.Parallel()
	for mode, want := range map[stubs.Mode][]string{
		stubs.ModeStandalone: {checks.IDMockControl},
		stubs.ModeLeg:        {checks.IDMockControl, checks.IDMockEndpoints},
	} {
		rep := runMockEndpoints(t, mode, true, sampleadapter.MutantMockControlDirect)
		if got := failedIDs(rep); !slices.Equal(got, want) {
			t.Errorf("%s: red %v, want %v", mode, got, want)
		}
	}
}

func TestMockEndpointsAreRefusedUnderImport(t *testing.T) {
	t.Parallel()
	rep, err := harness.Run(context.Background(), harness.Config{Items: sampleItems, Profile: checks.ProfileImport, MockEndpoints: true})
	if rep.Exit != harness.ExitUsage || err == nil || err.Error() != harness.MockEndpointsImportRefusal {
		t.Fatalf("exit %d, error %v; want the usage refusal", rep.Exit, err)
	}
}

// The expected value is the protocol and url of each mock of the accepted open answer: what else
// an entry holds is not part of it, and must not be in what a test sends.
func TestMockEndpointsAreComparedByProtocolAndURL(t *testing.T) {
	t.Parallel()
	base := runMockEndpoints(t, stubs.ModeStandalone, true, "").Input
	open := slices.IndexFunc(base.Calls, func(c stubs.Call) bool {
		return c.Service == stubs.ServiceCore && c.Method == http.MethodPost && c.Path == "/v1/test-runs" && c.Status == http.StatusCreated
	})
	mock := slices.IndexFunc(base.Calls, isMockCall)
	if open < 0 || mock < 0 {
		t.Fatal("the passing run holds no open or no request to a mock")
	}
	for _, tc := range []struct {
		name string
		pass bool
		vary func(answered, sent map[string]map[string]any)
	}{
		{"the answer holds an extra field and the body has two fields", true, func(answered, _ map[string]map[string]any) {
			answered["sample-http"]["token"] = "secret"
		}},
		{"the body holds the extra field too", false, func(answered, sent map[string]map[string]any) {
			answered["sample-http"]["token"] = "secret"
			sent["sample-http"]["token"] = "secret"
		}},
		{"the body misses one of two mocks", false, func(answered, _ map[string]map[string]any) {
			answered["sample-smtp"] = map[string]any{"protocol": "smtp", "url": "smtp://mock.example.test"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var answer map[string]json.RawMessage
			var answered, sent map[string]map[string]any
			decode := func(data []byte, into any) {
				if err := json.Unmarshal(data, into); err != nil {
					t.Fatal(err)
				}
			}
			encode := func(v any) []byte {
				data, err := json.Marshal(v)
				if err != nil {
					t.Fatal(err)
				}
				return data
			}
			in := base
			in.Calls = slices.Clone(base.Calls)
			decode(in.Calls[open].Response, &answer)
			decode(answer["endpoints"], &answered)
			decode(in.Calls[mock].Body, &sent)
			tc.vary(answered, sent)
			answer["endpoints"] = encode(answered)
			in.Calls[open].Response, in.Calls[mock].Body = encode(answer), encode(sent)
			results := checks.All(in)
			if r := results[len(results)-1]; r.ID != checks.IDMockEndpoints || r.Failed() == tc.pass {
				t.Errorf("want pass %v: %s", tc.pass, r.Line())
			}
		})
	}
}

func TestMockEndpointsCheckReadsTheRecording(t *testing.T) {
	t.Parallel()
	base := runMockEndpoints(t, stubs.ModeStandalone, true, "").Input
	for _, tc := range []struct {
		name string
		red  string
		vary func(c *stubs.Call)
	}{
		{"the body lacks a mock", checks.IDMockEndpoints, func(c *stubs.Call) { c.Body = []byte(`{}`) }},
		{"the body has another url", checks.IDMockEndpoints, func(c *stubs.Call) {
			c.Body = []byte(`{"sample-http":{"protocol":"http","url":"http://other.example.test"}}`)
		}},
		{"a traceparent the core did not hand out", checks.IDMockEndpoints, func(c *stubs.Call) {
			c.Header.Set("Traceparent", "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01")
		}},
		{"the call went to the inherited address", checks.IDMockEndpoints, func(c *stubs.Call) { c.Path = checks.InheritedMockPath }},
		{"GET to the exact address", checks.IDMockControl, func(c *stubs.Call) { c.Method = http.MethodGet }},
		{"POST one segment below the address", checks.IDMockControl, func(c *stubs.Call) { c.Path += "/admin" }},
		{"POST without a traceparent", checks.IDMockControl, func(c *stubs.Call) { c.Header.Del("Traceparent") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := base
			in.Calls = slices.Clone(base.Calls)
			i := slices.IndexFunc(in.Calls, isMockCall)
			if i < 0 {
				t.Fatal("the passing run holds no request to a mock")
			}
			in.Calls[i].Header = in.Calls[i].Header.Clone()
			tc.vary(&in.Calls[i])
			for _, r := range checks.All(in) {
				if r.ID == tc.red && !r.Failed() {
					t.Errorf("%s stayed green: %s", r.ID, r.Line())
				}
			}
		})
	}
}
