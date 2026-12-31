package reporter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
)

// The scenarios file names, for one test, the settings one mock must hold while that test runs:
//
//	{"scenarios": [{"test": "<package>.<TestName>",
//	  "scenario": {"mock": "<name>", "settings": {"<setting>": <any JSON value>}}}]}
type scenarioFile struct {
	Scenarios []scenarioEntry `json:"scenarios"`
}

type scenarioEntry struct {
	Test     string   `json:"test"`
	Scenario scenario `json:"scenario"`
}

// scenario is one mock and its settings. A setting's name and value are sent as written: the Mock
// Studio core judges them against the mock's manifest, the adapter does not.
type scenario struct {
	Mock     string                     `json:"mock"`
	Settings map[string]json.RawMessage `json:"settings"`
}

// mockName is the contract's pattern of a mock's name. A name is part of the path that is called,
// so nothing else (".." or a slash) may reach it.
var mockName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,62}$`)

// readScenarios reads a scenarios file and refuses, naming the entry, one that cannot be used.
// Entries are numbered from 1, in the order of the file.
func readScenarios(path string) ([]scenarioEntry, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("the scenarios file cannot be read: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var file scenarioFile
	if err := dec.Decode(&file); err != nil {
		return nil, fmt.Errorf("the scenarios file %s does not parse: %w", path, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("the scenarios file %s has text after the end of its JSON document", path)
	}
	seen := map[string]int{}
	for i, e := range file.Scenarios {
		n := i + 1
		if e.Test == "" {
			return nil, fmt.Errorf("entry %d of %s has no test", n, path)
		}
		switch {
		case e.Scenario.Mock == "":
			return nil, fmt.Errorf("entry %d (%s) of %s has no scenario.mock", n, e.Test, path)
		case !mockName.MatchString(e.Scenario.Mock):
			return nil, fmt.Errorf("entry %d (%s) of %s names the mock %q, which is not a mock name (%s)", n, e.Test, path, e.Scenario.Mock, mockName)
		case len(e.Scenario.Settings) == 0:
			return nil, fmt.Errorf("entry %d (%s) of %s has no setting in scenario.settings", n, e.Test, path)
		case seen[e.Test] != 0:
			return nil, fmt.Errorf("entry %d of %s names %s again (entry %d); a test has one scenario", n, path, e.Test, seen[e.Test])
		}
		seen[e.Test] = n
	}
	return file.Scenarios, nil
}

// matchScenarios keeps, by test, the entries that name a listed test. It refuses an entry whose
// package was listed without that test and, outside a leg, one whose mock the run would not hold.
// An entry of a package that was not listed, or could not be, is said to be unused and nothing more.
func (r *reporter) matchScenarios(entries []scenarioEntry, items []Item) int {
	listed, unlisted, tests := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, it := range items {
		if it.ListFailure != "" {
			unlisted[it.Package] = true
			continue
		}
		listed[it.Package], tests[it.display()] = true, true
	}
	r.scenarios = map[string]scenario{}
	for i, e := range entries {
		pkg := e.Test[:max(strings.LastIndex(e.Test, "."), 0)] // a test's name holds no dot
		switch {
		case unlisted[pkg]:
			r.logf("entry %d (%s) of the scenarios file was not used: listing its package failed.", i+1, e.Test)
		case !listed[pkg]:
			r.logf("entry %d (%s) of the scenarios file was not used: its package was not listed.", i+1, e.Test)
		case !tests[e.Test]:
			r.logf("refused: entry %d (%s) of the scenarios file names no test of the listed package %s. NEXT — name a test that package holds, as <package>.<TestName>, or remove the entry.", i+1, e.Test, pkg)
			return ExitRefused
		case r.env[envLegRunID] == "" && !slices.Contains(r.cfg.Mocks, e.Scenario.Mock):
			r.logf("refused: entry %d (%s) of the scenarios file sets the mock %s, which the test run would not hold. NEXT — add -mock %s.", i+1, e.Test, e.Scenario.Mock, e.Scenario.Mock)
			return ExitRefused
		default:
			r.scenarios[e.Test] = e.Scenario
		}
	}
	return ExitPass
}

// runUnderScenario runs one item with the mock settings its entry asks for, and puts the mocks
// back afterwards. A test whose scenario was not set is not run, and after a reset that failed no
// later test is: a test never runs on mocks that are not as it declared them.
func (r *reporter) runUnderScenario(ctx context.Context, it Item, env []string) Outcome {
	// An item that stands for a package runs no test; it keeps its own failure text.
	if r.resetFailedAfter != "" && it.ListFailure == "" {
		return notRun("the mocks are in an unknown state, because their reset failed after " + r.resetFailedAfter)
	}
	sc, ok := r.scenarios[it.display()]
	if !ok {
		return r.cfg.Runner.Run(ctx, it, env)
	}
	token := r.opened.RunCredential
	if r.env[envLegRunID] != "" {
		token = r.env[envLegToken]
	}
	core := strings.TrimRight(r.opened.MocksCoreURL, "/")
	switch {
	case core == "":
		return notRun("the mock " + sc.Mock + " could not be set: the answer that opened the test run names no mocks_core_url")
	case token == "":
		return notRun("the mock " + sc.Mock + " could not be set: there is no run credential")
	}
	run := core + "/v1/runs/" + url.PathEscape(r.opened.RunID)
	var out Outcome
	if err := r.controlMocks(ctx, http.MethodPut, run+"/mocks/"+sc.Mock+"/settings", token, sc.Settings); err != nil {
		out = notRun("the mock " + sc.Mock + " could not be set: " + err.Error())
	} else {
		out = r.cfg.Runner.Run(ctx, it, env)
	}
	// Reset after every attempt to set: a lost answer may hide a setting that was applied.
	if err := r.controlMocks(ctx, http.MethodPost, run+"/reset", token, nil); err != nil {
		r.resetFailedAfter = it.display()
		r.logf("the mocks were not reset after %s: %v. No later test is run. NEXT — check the Mock Studio core and run again.", r.resetFailedAfter, err)
	}
	return out
}

// controlMocks sends one call to the Mock Studio core and says why it did not take effect.
func (r *reporter) controlMocks(ctx context.Context, method, target, token string, body any) error {
	var ref refusal
	status, err := r.call(ctx, method, target, token, nil, body, &ref)
	switch {
	case err != nil:
		err = fmt.Errorf("the call got no answer: %w", err)
	case status/100 == 2:
		return nil
	case ref.ReasonCode != "":
		err = fmt.Errorf("the Mock Studio core refused it [%s]: %s", ref.ReasonCode, ref.Message)
	default:
		err = fmt.Errorf("the Mock Studio core answered status %d", status)
	}
	r.refusals++
	return err
}

func notRun(why string) Outcome {
	return Outcome{Result: ResultError, Failure: "the test was not run: " + why}
}
