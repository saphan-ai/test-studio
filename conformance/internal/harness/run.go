package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"time"

	"github.com/saphan-ai/test-studio/conformance/internal/checks"
	"github.com/saphan-ai/test-studio/conformance/internal/proto"
	"github.com/saphan-ai/test-studio/conformance/internal/schemas"
	"github.com/saphan-ai/test-studio/conformance/internal/stubs"
)

// Exit codes of the runner (specification section "Running the suite").
const (
	ExitPass      = 0 // every check passed
	ExitFail      = 1 // a check failed
	ExitRefused   = 2 // the adapter was refused before checking: unknown spec version
	ExitNoAdapter = 3 // the adapter's command could not be started, or never reached the core
	ExitUsage     = 4 // the suite itself could not run: bad flags, no specification directory
)

// DefaultTimeout bounds one run of the adapter's command.
const DefaultTimeout = 120 * time.Second

// DefaultLaunchProject is a project name for a caller that asks for the check without a name of its own;
// it differs from any name an adapter would pick by itself, so an adapter that ignores the variable is seen.
const DefaultLaunchProject = "conformance-launch-project"

// MockEndpointsImportRefusal is why mock-endpoints-handed-on cannot be asked for under the import profile.
const MockEndpointsImportRefusal = "--mock-endpoints was refused with --profile import, because an import adapter's tests ran before the run was opened, so none could be handed its mocks' addresses"

// Config is one run of the suite.
type Config struct {
	Command  []string
	Mode     stubs.Mode
	Profile  string // checks.ProfileLive (or empty) or checks.ProfileImport
	Items    int
	SpecDir  string
	Timeout  time.Duration
	Hosts    Hosts
	Launcher Launcher
	WorkDir  string // where the run result file is placed; a temporary directory when empty
	// LaunchProject, when not empty, is put in the adapter's environment as TESTS_PROJECT, and
	// run-opened then requires the adapter to send it as the project (specification section 4).
	LaunchProject string
	// MockEndpoints adds the check mock-endpoints-handed-on and puts an inherited TESTS_MOCK_ENDPOINTS
	// in the adapter's environment (specification section 4). Refused under the import profile.
	MockEndpoints bool
}

// Report is the outcome of a run.
type Report struct {
	Lines   []string // the lines the runner prints, in order
	Exit    int
	Results []checks.Result
	Calls   []stubs.Call
	Input   checks.Input // what the checks read, for callers that want to re-run or vary them
}

// Run starts the stubs, starts the adapter's command against them, and checks the recording.
func Run(ctx context.Context, cfg Config) (Report, error) {
	if cfg.Items < 1 {
		return Report{Exit: ExitUsage}, errors.New("--items must be the number of test items in the adapter's sample project, 1 or more")
	}
	if cfg.Profile != "" && cfg.Profile != checks.ProfileLive && cfg.Profile != checks.ProfileImport {
		return Report{Exit: ExitUsage}, fmt.Errorf("--profile is %q; it must be %s or %s", cfg.Profile, checks.ProfileLive, checks.ProfileImport)
	}
	if cfg.MockEndpoints && cfg.Profile == checks.ProfileImport {
		return Report{Exit: ExitUsage}, errors.New(MockEndpointsImportRefusal)
	}
	val, err := schemas.Load(cfg.SpecDir)
	if err != nil {
		return Report{Exit: ExitUsage}, err
	}
	workDir := cfg.WorkDir
	if workDir == "" {
		if workDir, err = os.MkdirTemp("", "tests-conformance-"); err != nil {
			return Report{Exit: ExitUsage}, err
		}
		defer os.RemoveAll(workDir) // a scratch directory of this run only
	}
	stack := stubs.New(cfg.Mode, val)
	coreH, mocksH, worldH := stack.Handlers()
	defer cfg.Hosts.Close()
	coreURL, err := cfg.Hosts.Serve("core", coreH)
	if err != nil {
		return Report{Exit: ExitUsage}, err
	}
	mocksURL, err := cfg.Hosts.Serve("mocks", mocksH)
	if err != nil {
		return Report{Exit: ExitUsage}, err
	}
	worldURL, err := cfg.Hosts.Serve("world", worldH)
	if err != nil {
		return Report{Exit: ExitUsage}, err
	}
	stack.SetURLs(coreURL, mocksURL, worldURL)

	resultPath := filepath.Join(workDir, "run-result.json")
	env := []string{
		proto.EnvCoreURL + "=" + coreURL, proto.EnvResultFile + "=" + resultPath,
		proto.EnvSutURL + "=" + worldURL + "/sut",
	}
	if cfg.LaunchProject != "" {
		env = append(env, proto.EnvProject+"="+cfg.LaunchProject)
	}
	if cfg.MockEndpoints {
		inherited, err := json.Marshal(map[string]proto.Endpoint{"sample-http": {Protocol: "http", URL: worldURL + checks.InheritedMockPath}})
		if err != nil {
			return Report{Exit: ExitUsage}, err
		}
		env = append(env, proto.EnvMockEndpoints+"="+string(inherited))
	}
	legRun, legToken := stack.LegEnv()
	if cfg.Mode == stubs.ModeLeg {
		env = append(env, proto.EnvLegRunID+"="+legRun, proto.EnvLegToken+"="+legToken, proto.EnvMocksURL+"="+mocksURL)
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := cfg.Launcher.Launch(runCtx, Launch{Args: cfg.Command, Env: env})
	if err != nil {
		return Report{Exit: ExitNoAdapter, Lines: []string{"REFUSED adapter-not-started — the adapter command could not be started: " + err.Error()}}, nil
	}
	calls := stack.Rec.Calls()
	if !anyCore(calls) {
		return Report{Exit: ExitNoAdapter, Calls: calls, Lines: []string{
			fmt.Sprintf("REFUSED adapter-never-reached-core — the adapter command ran (exit %d) and made no call to %s=%s", out.ExitCode, proto.EnvCoreURL, coreURL)}}, nil
	}
	var resultRaw []byte
	if b, err := os.ReadFile(resultPath); err == nil {
		resultRaw = b
	}
	input := checks.Input{
		Calls: calls, Mode: cfg.Mode, Profile: cfg.Profile, Items: cfg.Items, LaunchProject: cfg.LaunchProject, MockEndpoints: cfg.MockEndpoints, LegRunID: legRun, LegToken: legToken,
		Served: stack.Served(), Stdout: out.Stdout, Stderr: out.Stderr, ResultRaw: resultRaw, Validator: val,
	}
	rep := render(cfg, out, calls, checks.All(input))
	rep.Input = input
	return rep, nil
}

func anyCore(calls []stubs.Call) bool {
	for _, c := range calls {
		if c.Service == stubs.ServiceCore {
			return true
		}
	}
	return false
}

func render(cfg Config, out Output, calls []stubs.Call, results []checks.Result) Report {
	rep := Report{Calls: calls, Results: results}
	if declared, refused := checks.DeclaredVersionRefused(calls); refused {
		for _, r := range results {
			if r.ID == checks.IDSpecVersion {
				rep.Results = []checks.Result{r}
				rep.Lines = append(rep.Lines, r.Line())
			}
		}
		rep.Lines = append(rep.Lines, fmt.Sprintf("REFUSED spec-version-unsupported — the adapter declared spec version %q and the core serves %s; no other check was made", declared, proto.SpecVersion))
		rep.Exit = ExitRefused
		return rep
	}
	failed, na := 0, 0
	for _, r := range results {
		rep.Lines = append(rep.Lines, r.Line())
		switch {
		case r.Failed():
			failed++
		case r.NotApplicable:
			na++
		}
	}
	if cfg.Profile == checks.ProfileImport {
		rep.Lines = append(rep.Lines, fmt.Sprintf("SUMMARY %d checks, %d passed, %d failed, %d not applicable (import profile)", len(results), len(results)-failed-na, failed, na))
	} else {
		rep.Lines = append(rep.Lines, fmt.Sprintf("SUMMARY %d checks, %d passed, %d failed (%s mode)", len(results), len(results)-failed, failed, cfg.Mode))
	}
	if cfg.Profile == checks.ProfileImport {
		rep.Lines = append(rep.Lines, "remark: under the import profile this run says nothing about whether a test's requests carried a traceparent to the system under test; "+checks.IDTraceparent+" and the stand-in-system half of "+checks.IDComposition+" were not measured")
	}
	if out.TimedOut {
		rep.Lines = append(rep.Lines, "remark: the adapter command was stopped at the timeout; checks that needed what it had not yet done failed for that reason")
	}
	rep.Lines = append(rep.Lines,
		"remark: this run measured one adapter run in "+string(cfg.Mode)+" mode only; run it again in the other mode before claiming either",
		"remark: the stubs serve one request at a time, so the suite does not measure an adapter's behaviour under concurrent steps")
	rep.Exit = ExitPass
	if failed > 0 {
		rep.Exit = ExitFail
	}
	return rep
}
