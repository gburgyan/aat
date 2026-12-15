package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gburgyan/aat/adapter"
	"github.com/gburgyan/aat/archive"
	"github.com/gburgyan/aat/config"
	"github.com/gburgyan/aat/engine"
	"github.com/gburgyan/aat/graph"
	"github.com/gburgyan/aat/plan"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- discoverBatchPlans tests ---

func TestDiscoverBatchPlans_AllPlans(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "alpha.yaml"), "execution:\n  steps: []\n")
	writeFile(t, filepath.Join(dir, "beta.yaml"), "execution:\n  steps: []\n")

	entries, source, err := discoverBatchPlans([]string{dir}, "")
	require.NoError(t, err)
	assert.Equal(t, "all", source)
	assert.Len(t, entries, 2)
	assert.Equal(t, "alpha.yaml", entries[0].Name)
	assert.Equal(t, "beta.yaml", entries[1].Name)
}

func TestDiscoverBatchPlans_FilterByDirectory(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "booking"), 0755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "booking-legacy"), 0755))
	writeFile(t, filepath.Join(dir, "booking", "one-way.yaml"), "execution:\n  steps: []\n")
	writeFile(t, filepath.Join(dir, "booking", "round-trip.yaml"), "execution:\n  steps: []\n")
	writeFile(t, filepath.Join(dir, "booking-legacy", "one-way.yaml"), "execution:\n  steps: []\n")
	writeFile(t, filepath.Join(dir, "bookings.yaml"), "execution:\n  steps: []\n")
	writeFile(t, filepath.Join(dir, "search.yaml"), "execution:\n  steps: []\n")

	for _, filter := range []string{"booking", "booking/", "./booking"} {
		entries, source, err := discoverBatchPlans([]string{dir}, filter)
		require.NoError(t, err, filter)
		assert.Equal(t, filter, source)
		var names []string
		for _, e := range entries {
			names = append(names, filepath.ToSlash(e.Name))
		}
		assert.Equal(t, []string{"booking/one-way.yaml", "booking/round-trip.yaml"}, names, filter)
	}
}

func TestMatchesBatchFilter(t *testing.T) {
	tests := []struct {
		name, filter string
		want         bool
	}{
		{"smoke.yaml", "smoke", true},
		{"smoke.yaml", "smoke.yaml", true},
		{"smoke-eu.yaml", "smoke", false},
		{"negative/state-machine.yaml", "negative", true},
		{"negative/state-machine.yaml", "negative/", true},
		{"negative/state-machine.yaml", "negative/state-machine", true},
		{"negative/state-machine.yaml", "state-machine", false},
		{"negative-old/state-machine.yaml", "negative", false},
		{"a/b/c.yml", "a/b", true},
		{"a/b/c.yml", ".", true},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, matchesBatchFilter(tt.name, tt.filter), "%s with filter %s", tt.name, tt.filter)
	}
}

func TestDiscoverBatchPlans_AbsolutePath(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "plan.yaml"), "execution:\n  steps: []\n")

	entries, source, err := discoverBatchPlans(nil, dir)
	require.NoError(t, err)
	assert.Equal(t, dir, source)
	assert.Len(t, entries, 1)
}

func TestDiscoverBatchPlans_AbsolutePathMissing(t *testing.T) {
	_, _, err := discoverBatchPlans(nil, filepath.Join(t.TempDir(), "missing"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "plan directory not found")
}

func TestDiscoverBatchPlans_NoPlanDirs(t *testing.T) {
	_, _, err := discoverBatchPlans(nil, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no plan directories configured")
}

func TestDiscoverBatchPlans_EmptyDir(t *testing.T) {
	dir := t.TempDir()
	_, _, err := discoverBatchPlans([]string{dir}, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no plans in the plan directories")
}

func TestDiscoverBatchPlans_FilterNoMatch(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "search.yaml"), "execution:\n  steps: []\n")

	_, _, err := discoverBatchPlans([]string{dir}, "booking")
	require.Error(t, err)
	assert.Contains(t, err.Error(), `no plans match "booking"`)
}

// --- planBaseName tests ---

func TestPlanBaseName(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"complex-card.yaml", "complex-card"},
		{"booking/one-way.yml", "booking/one-way"},
		{"no-extension", "no-extension"},
		{"file.json", "file.json"},
	}
	for _, tc := range tests {
		assert.Equal(t, tc.want, planBaseName(tc.input), "planBaseName(%q)", tc.input)
	}
}

// --- formatDuration tests ---

func TestFormatDuration_Milliseconds(t *testing.T) {
	assert.Equal(t, "450ms", formatDuration(450_000_000)) // 450ms in nanoseconds
}

func TestFormatDuration_Seconds(t *testing.T) {
	assert.Equal(t, "2.5s", formatDuration(2_500_000_000))
}

// --- batchExitCode tests ---

func TestBatchExitCode_AllPassed(t *testing.T) {
	res := &batchResult{
		summary: &BatchSummary{
			Outcome: "passed",
			Summary: BatchStats{TotalPlans: 2, PassedPlans: 2},
		},
	}
	assert.Equal(t, 0, batchExitCode(res))
}

func TestBatchExitCode_AnyFailed(t *testing.T) {
	res := &batchResult{
		summary: &BatchSummary{
			Outcome: "failed",
			Summary: BatchStats{TotalPlans: 2, PassedPlans: 1, FailedPlans: 1},
		},
	}
	assert.Equal(t, 1, batchExitCode(res))
}

func TestBatchExitCode_AnyError(t *testing.T) {
	res := &batchResult{
		summary: &BatchSummary{
			Outcome: "error",
			Summary: BatchStats{TotalPlans: 2, PassedPlans: 1, ErrorPlans: 1},
		},
	}
	assert.Equal(t, exitCodeInfra, batchExitCode(res))
}

func TestBatchExitCode_SetupError(t *testing.T) {
	res := &batchResult{setupErr: true}
	assert.Equal(t, exitCodeInfra, batchExitCode(res))
}

func TestBatchExitCode_NilSummary(t *testing.T) {
	res := &batchResult{}
	assert.Equal(t, exitCodeInfra, batchExitCode(res))
}

// --- batchCommand integration tests ---

func TestBatchCommand_NoPlans(t *testing.T) {
	planDir := t.TempDir()
	envFile := writeTestEnv(t, "none", "https://api.example.com")
	outputDir := filepath.Join(t.TempDir(), "runs")

	var buf bytes.Buffer
	res := batchCommand(context.Background(), &batchArgs{
		runArgs: runArgs{
			EnvPath:       envFile,
			GraphPath:     "testdata/test_graph.yaml",
			TemplatesPath: "testdata/templates",
			OutputDir:     outputDir,
		},
		PlanDirs: []string{planDir},
	}, &buf)

	assert.True(t, res.setupErr)
	assert.Nil(t, res.summary)
	require.Error(t, res.err)
	assert.Contains(t, res.err.Error(), "no plans in the plan directories")
	assert.Equal(t, 2, batchExitCode(res))
}

func TestBatchCommand_SinglePlan_Passed(t *testing.T) {
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"result": "ok"})
	}))
	defer apiServer.Close()

	planDir := t.TempDir()
	writeFile(t, filepath.Join(planDir, "test.yaml"), "execution:\n  steps:\n    - node: testNode\n      values:\n        input1: hello\n")

	envFile := writeTestEnv(t, "none", apiServer.URL)
	outputDir := filepath.Join(t.TempDir(), "runs")

	res := batchCommand(context.Background(), &batchArgs{
		runArgs: runArgs{
			EnvPath:       envFile,
			GraphPath:     "testdata/test_graph.yaml",
			TemplatesPath: "testdata/templates",
			OutputDir:     outputDir,
		},
		PlanDirs: []string{planDir},
	}, io.Discard)

	require.NotNil(t, res.summary)
	assert.Equal(t, "passed", res.summary.Outcome)
	require.Len(t, res.summary.Runs, 1)
	assert.Equal(t, "test", res.summary.Runs[0].PlanName)
	assert.Equal(t, "passed", res.summary.Runs[0].Outcome)
	assert.Equal(t, 1, res.summary.Summary.TotalPlans)
	assert.Equal(t, 1, res.summary.Summary.PassedPlans)
	assert.Equal(t, 0, res.summary.Summary.FailedPlans)
}

func TestBatchCommand_MultiplePlans(t *testing.T) {
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"result": "ok"})
	}))
	defer apiServer.Close()

	planDir := t.TempDir()
	writeFile(t, filepath.Join(planDir, "alpha.yaml"), "execution:\n  steps:\n    - node: testNode\n      values:\n        input1: hello\n")
	writeFile(t, filepath.Join(planDir, "beta.yaml"), "execution:\n  steps:\n    - node: testNode\n      values:\n        input1: world\n")

	envFile := writeTestEnv(t, "none", apiServer.URL)
	outputDir := filepath.Join(t.TempDir(), "runs")

	res := batchCommand(context.Background(), &batchArgs{
		runArgs: runArgs{
			EnvPath:       envFile,
			GraphPath:     "testdata/test_graph.yaml",
			TemplatesPath: "testdata/templates",
			OutputDir:     outputDir,
		},
		PlanDirs: []string{planDir},
	}, io.Discard)

	require.NotNil(t, res.summary)
	assert.Equal(t, "passed", res.summary.Outcome)
	assert.Len(t, res.summary.Runs, 2)
	assert.Equal(t, 2, res.summary.Summary.TotalPlans)
	assert.Equal(t, 2, res.summary.Summary.PassedPlans)
}

func TestBatchCommand_OneFailedPlan(t *testing.T) {
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error": "bad request"}`))
	}))
	defer apiServer.Close()

	planDir := t.TempDir()
	writeFile(t, filepath.Join(planDir, "fail.yaml"), "execution:\n  steps:\n    - node: testNode\n      values:\n        input1: hello\n")

	envFile := writeTestEnv(t, "none", apiServer.URL)
	outputDir := filepath.Join(t.TempDir(), "runs")

	res := batchCommand(context.Background(), &batchArgs{
		runArgs: runArgs{
			EnvPath:       envFile,
			GraphPath:     "testdata/test_graph.yaml",
			TemplatesPath: "testdata/templates",
			OutputDir:     outputDir,
		},
		PlanDirs: []string{planDir},
	}, io.Discard)

	require.NotNil(t, res.summary)
	assert.Equal(t, "failed", res.summary.Outcome)
	assert.Equal(t, 1, res.summary.Summary.FailedPlans)
	assert.Equal(t, 1, batchExitCode(res))
}

func TestBatchCommand_MixedResults(t *testing.T) {
	reqCount := 0
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount++
		w.Header().Set("Content-Type", "application/json")
		if reqCount == 1 {
			_ = json.NewEncoder(w).Encode(map[string]string{"result": "ok"})
		} else {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error": "bad"}`))
		}
	}))
	defer apiServer.Close()

	planDir := t.TempDir()
	writeFile(t, filepath.Join(planDir, "alpha.yaml"), "execution:\n  steps:\n    - node: testNode\n      values:\n        input1: hello\n")
	writeFile(t, filepath.Join(planDir, "beta.yaml"), "execution:\n  steps:\n    - node: testNode\n      values:\n        input1: world\n")

	envFile := writeTestEnv(t, "none", apiServer.URL)
	outputDir := filepath.Join(t.TempDir(), "runs")

	res := batchCommand(context.Background(), &batchArgs{
		runArgs: runArgs{
			EnvPath:       envFile,
			GraphPath:     "testdata/test_graph.yaml",
			TemplatesPath: "testdata/templates",
			OutputDir:     outputDir,
		},
		PlanDirs: []string{planDir},
	}, io.Discard)

	require.NotNil(t, res.summary)
	assert.Equal(t, "failed", res.summary.Outcome)
	assert.Equal(t, 2, res.summary.Summary.TotalPlans)
	assert.Equal(t, 1, res.summary.Summary.PassedPlans)
	assert.Equal(t, 1, res.summary.Summary.FailedPlans)
}

// TestBatchCommand_SummaryListsFailures checks that a batch's closing summary
// says why each plan that failed did, after the progress and before the
// totals, and leaves out the plans that passed.
func TestBatchCommand_SummaryListsFailures(t *testing.T) {
	reqCount := 0
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount++
		w.Header().Set("Content-Type", "application/json")
		if reqCount == 2 { // beta, which runs after alpha
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error": {"code": "unavailable_feature", "message": "This feature is unavailable."}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"result": "ok"})
	}))
	defer apiServer.Close()

	planDir := t.TempDir()
	writeFile(t, filepath.Join(planDir, "alpha.yaml"), "execution:\n  steps:\n    - node: testNode\n      values:\n        input1: hello\n")
	writeFile(t, filepath.Join(planDir, "beta.yaml"), "execution:\n  steps:\n    - node: testNode\n      values:\n        input1: world\n")

	var out bytes.Buffer
	res := batchCommand(context.Background(), &batchArgs{
		runArgs: runArgs{
			EnvPath:       writeTestEnv(t, "none", apiServer.URL),
			GraphPath:     "testdata/test_graph.yaml",
			TemplatesPath: "testdata/templates",
			OutputDir:     filepath.Join(t.TempDir(), "runs"),
		},
		PlanDirs: []string{planDir},
	}, &out)

	require.NotNil(t, res.summary)
	output := out.String()
	failure := "\nbeta: FAILED: step \"testNode\" returned status 403: This feature is unavailable. [code: unavailable_feature]\n"
	require.Contains(t, output, failure)
	assert.Less(t, strings.Index(output, failure), strings.Index(output, "Batch: 1/2 PASSED, 1 FAILED"), "the failures come before the totals")
	assert.NotContains(t, output, "\nalpha: ", "a plan that passed is not listed")
}

func TestBatchRunLine(t *testing.T) {
	tests := []struct {
		name string
		run  BatchRunResult
		want string
	}{
		{"passed", BatchRunResult{PlanName: "smoke", Outcome: "passed"}, "smoke: PASSED"},
		{"passed on a retry", BatchRunResult{PlanName: "smoke", Outcome: "passed", Attempts: 2}, "smoke: PASSED (2 attempts)"},
		{"failed", BatchRunResult{PlanName: "smoke", Outcome: "failed", Error: `step "pay" returned status 402`}, `smoke: FAILED: step "pay" returned status 402`},
		{"failed without an error", BatchRunResult{PlanName: "smoke", Outcome: "failed"}, "smoke: FAILED"},
		{"error after retries", BatchRunResult{PlanName: "smoke", Outcome: "error", Error: "connection refused", Attempts: 3}, "smoke: ERROR: connection refused (3 attempts)"},
		{"aborted", BatchRunResult{PlanName: "smoke", Outcome: "aborted", Error: "interrupted"}, "smoke: ABORTED"},
		{"skipped", BatchRunResult{PlanName: "smoke", Permutation: "premium", Outcome: "skipped", DuplicateOf: "smoke [(base)]"}, "smoke [premium]: SKIPPED (duplicate of smoke [(base)])"},
		{"unknown outcome", BatchRunResult{PlanName: "smoke", Outcome: "running"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, batchRunLine(tt.run, false))
		})
	}
}

func TestBatchCommand_WritesBatchJSON(t *testing.T) {
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"result": "ok"})
	}))
	defer apiServer.Close()

	planDir := t.TempDir()
	writeFile(t, filepath.Join(planDir, "test.yaml"), "execution:\n  steps:\n    - node: testNode\n      values:\n        input1: hello\n")

	envFile := writeTestEnv(t, "none", apiServer.URL)
	outputDir := filepath.Join(t.TempDir(), "runs")

	res := batchCommand(context.Background(), &batchArgs{
		runArgs: runArgs{
			EnvPath:       envFile,
			GraphPath:     "testdata/test_graph.yaml",
			TemplatesPath: "testdata/templates",
			OutputDir:     outputDir,
		},
		PlanDirs: []string{planDir},
	}, io.Discard)

	require.NotEmpty(t, res.batchDir)

	// Read and validate batch.json
	batchJSONPath := filepath.Join(res.batchDir, "batch.json")
	ba, err := archive.ReadBatch(batchJSONPath)
	require.NoError(t, err)
	assert.Equal(t, "passed", ba.Result.Outcome)
	assert.Equal(t, 1, ba.Result.TotalRuns)
	assert.Len(t, ba.Runs, 1)
	assert.Equal(t, "test", ba.Runs[0].PlanName)
	assert.NotEmpty(t, ba.Metadata.BatchID)
}

func TestBatchCommand_ArchiveStructure(t *testing.T) {
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"result": "ok"})
	}))
	defer apiServer.Close()

	planDir := t.TempDir()
	writeFile(t, filepath.Join(planDir, "plan1.yaml"), "execution:\n  steps:\n    - node: testNode\n      values:\n        input1: hello\n")
	writeFile(t, filepath.Join(planDir, "plan2.yaml"), "execution:\n  steps:\n    - node: testNode\n      values:\n        input1: world\n")

	envFile := writeTestEnv(t, "none", apiServer.URL)
	outputDir := filepath.Join(t.TempDir(), "runs")

	res := batchCommand(context.Background(), &batchArgs{
		runArgs: runArgs{
			EnvPath:       envFile,
			GraphPath:     "testdata/test_graph.yaml",
			TemplatesPath: "testdata/templates",
			OutputDir:     outputDir,
		},
		PlanDirs: []string{planDir},
	}, io.Discard)

	require.NotEmpty(t, res.batchDir)

	// Verify batch directory structure:
	// batchDir/
	//   batch.json
	//   run-YYYYMMDD-HHMMSS-XXXXXXXX/archive.json  (for each plan)
	entries, err := os.ReadDir(res.batchDir)
	require.NoError(t, err)

	// Should have batch.json + 2 run directories
	var runDirs []string
	hasBatchJSON := false
	for _, e := range entries {
		if e.Name() == "batch.json" {
			hasBatchJSON = true
		} else if e.IsDir() {
			runDirs = append(runDirs, e.Name())
		}
	}
	assert.True(t, hasBatchJSON, "batch.json should exist")
	assert.Len(t, runDirs, 2, "should have 2 run directories")

	// Each run dir should contain archive.json
	for _, rd := range runDirs {
		archivePath := filepath.Join(res.batchDir, rd, "archive.json")
		_, err := os.Stat(archivePath)
		assert.NoError(t, err, "archive.json should exist in %s", rd)
	}
}

func TestBatchCommand_SetupError(t *testing.T) {
	planDir := t.TempDir()
	writeFile(t, filepath.Join(planDir, "test.yaml"), "execution:\n  steps:\n    - node: testNode\n      values:\n        input1: hello\n")

	res := batchCommand(context.Background(), &batchArgs{
		runArgs: runArgs{
			EnvPath:       "nonexistent.yaml",
			GraphPath:     "testdata/test_graph.yaml",
			TemplatesPath: "testdata/templates",
			OutputDir:     filepath.Join(t.TempDir(), "runs"),
		},
		PlanDirs: []string{planDir},
	}, io.Discard)

	assert.True(t, res.setupErr)
	assert.Error(t, res.err)
	assert.Equal(t, exitCodeInfra, batchExitCode(res))
}

func TestBatchCommand_InvalidPlan(t *testing.T) {
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"result": "ok"})
	}))
	defer apiServer.Close()

	planDir := t.TempDir()
	// Plan references a node that doesn't exist
	writeFile(t, filepath.Join(planDir, "bad.yaml"), "execution:\n  steps:\n    - node: nonExistentNode\n      values:\n        foo: bar\n")

	envFile := writeTestEnv(t, "none", apiServer.URL)
	outputDir := filepath.Join(t.TempDir(), "runs")

	res := batchCommand(context.Background(), &batchArgs{
		runArgs: runArgs{
			EnvPath:       envFile,
			GraphPath:     "testdata/test_graph.yaml",
			TemplatesPath: "testdata/templates",
			OutputDir:     outputDir,
		},
		PlanDirs: []string{planDir},
	}, io.Discard)

	require.NotNil(t, res.summary)
	assert.Equal(t, "error", res.summary.Outcome)
	assert.Equal(t, 1, res.summary.Summary.ErrorPlans)
	require.Len(t, res.summary.Runs, 1)
	assert.Equal(t, "error", res.summary.Runs[0].Outcome)
	assert.NotEmpty(t, res.summary.Runs[0].Error)
}

// --- executeBatch output mode tests ---

func TestExecuteBatch_JSONOutput(t *testing.T) {
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"result": "ok"})
	}))
	defer apiServer.Close()

	planDir := t.TempDir()
	writeFile(t, filepath.Join(planDir, "test.yaml"), "execution:\n  steps:\n    - node: testNode\n      values:\n        input1: hello\n")

	envFile := writeTestEnv(t, "none", apiServer.URL)
	outputDir := filepath.Join(t.TempDir(), "runs")

	// Capture stdout
	oldStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	code := executeBatch(&batchArgs{
		runArgs: runArgs{
			EnvPath:       envFile,
			GraphPath:     "testdata/test_graph.yaml",
			TemplatesPath: "testdata/templates",
			OutputDir:     outputDir,
			JSON:          true,
		},
		PlanDirs: []string{planDir},
	})

	_ = w.Close()
	os.Stdout = oldStdout

	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)

	assert.Equal(t, 0, code)

	// Parse the JSON output
	var summary BatchSummary
	require.NoError(t, json.Unmarshal(buf.Bytes(), &summary), "stdout should be valid JSON: %s", buf.String())
	assert.Equal(t, "passed", summary.Outcome)
	assert.Len(t, summary.Runs, 1)
}

func TestExecuteBatch_QuietOutput(t *testing.T) {
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"result": "ok"})
	}))
	defer apiServer.Close()

	planDir := t.TempDir()
	writeFile(t, filepath.Join(planDir, "mytest.yaml"), "execution:\n  steps:\n    - node: testNode\n      values:\n        input1: hello\n")

	envFile := writeTestEnv(t, "none", apiServer.URL)
	outputDir := filepath.Join(t.TempDir(), "runs")

	// Capture stdout
	oldStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	code := executeBatch(&batchArgs{
		runArgs: runArgs{
			EnvPath:       envFile,
			GraphPath:     "testdata/test_graph.yaml",
			TemplatesPath: "testdata/templates",
			OutputDir:     outputDir,
			Quiet:         true,
		},
		PlanDirs: []string{planDir},
	})

	_ = w.Close()
	os.Stdout = oldStdout

	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)

	assert.Equal(t, 0, code)
	output := buf.String()
	assert.Contains(t, output, "mytest: PASSED")
	assert.Contains(t, output, "Batch: 1/1 PASSED")
}

// --- BatchSummary JSON serialization ---

func TestBatchSummary_JSONRoundTrip(t *testing.T) {
	summary := BatchSummary{
		Outcome: "failed",
		BatchID: "batch-20260222-120000-abcdef01",
		Runs: []BatchRunResult{
			{
				PlanName:    "alpha",
				Outcome:     "passed",
				StepCount:   3,
				PassedSteps: 3,
				DurationMs:  150,
			},
			{
				PlanName:    "beta",
				Outcome:     "failed",
				StepCount:   2,
				PassedSteps: 1,
				FailedSteps: 1,
				DurationMs:  200,
				Error:       "step failed",
			},
		},
		Summary: BatchStats{
			TotalPlans:  2,
			PassedPlans: 1,
			FailedPlans: 1,
			DurationMs:  350,
		},
		ArchivePath: "/tmp/runs/batch-xxx",
	}

	data, err := json.Marshal(summary)
	require.NoError(t, err)

	var parsed BatchSummary
	require.NoError(t, json.Unmarshal(data, &parsed))
	assert.Equal(t, summary.Outcome, parsed.Outcome)
	assert.Equal(t, summary.BatchID, parsed.BatchID)
	assert.Len(t, parsed.Runs, 2)
	assert.Equal(t, "alpha", parsed.Runs[0].PlanName)
	assert.Equal(t, "failed", parsed.Runs[1].Outcome)
	assert.Equal(t, 2, parsed.Summary.TotalPlans)
	assert.Equal(t, summary.ArchivePath, parsed.ArchivePath)
}

func TestBatchCommand_FilterBySubdir(t *testing.T) {
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"result": "ok"})
	}))
	defer apiServer.Close()

	planDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(planDir, "booking"), 0755))
	writeFile(t, filepath.Join(planDir, "booking", "oneway.yaml"), "execution:\n  steps:\n    - node: testNode\n      values:\n        input1: hello\n")
	writeFile(t, filepath.Join(planDir, "search.yaml"), "execution:\n  steps:\n    - node: testNode\n      values:\n        input1: world\n")

	envFile := writeTestEnv(t, "none", apiServer.URL)
	outputDir := filepath.Join(t.TempDir(), "runs")

	res := batchCommand(context.Background(), &batchArgs{
		runArgs: runArgs{
			EnvPath:       envFile,
			GraphPath:     "testdata/test_graph.yaml",
			TemplatesPath: "testdata/templates",
			OutputDir:     outputDir,
		},
		PlanDirs:   []string{planDir},
		FilterPath: "booking",
	}, io.Discard)

	require.NotNil(t, res.summary)
	assert.Equal(t, "passed", res.summary.Outcome)
	// Only the booking plan should have been run
	require.Len(t, res.summary.Runs, 1)
	assert.Contains(t, res.summary.Runs[0].PlanName, "oneway")
}

// --- Batch archive types tests ---

func TestGenerateBatchID_Format(t *testing.T) {
	id := archive.GenerateBatchID()
	assert.Regexp(t, `^batch-\d{8}-\d{6}-[0-9a-f]{8}$`, id)
}

func TestBatchArchive_WriteAndRead(t *testing.T) {
	ba := &archive.BatchArchive{
		Metadata: archive.BatchMetadata{
			Version: "1.0.0",
			BatchID: "batch-20260222-120000-abcdef01",
			Source:  "all",
		},
		Runs: []archive.BatchRunEntry{
			{
				PlanName:    "test",
				RunID:       "run-20260222-120001-abcdef01",
				Outcome:     "passed",
				StepCount:   1,
				PassedCount: 1,
				DurationMs:  100,
			},
		},
		Result: archive.BatchResult{
			Outcome:         "passed",
			TotalRuns:       1,
			PassedRuns:      1,
			TotalDurationMs: 100,
		},
	}

	path := filepath.Join(t.TempDir(), "batch.json")
	require.NoError(t, archive.WriteBatch(ba, path))

	loaded, err := archive.ReadBatch(path)
	require.NoError(t, err)
	assert.Equal(t, ba.Metadata.BatchID, loaded.Metadata.BatchID)
	assert.Equal(t, "passed", loaded.Result.Outcome)
	assert.Len(t, loaded.Runs, 1)
	assert.Equal(t, "test", loaded.Runs[0].PlanName)
}

// --- dedupScore tests ---

func TestDedupScore_ExactMatch(t *testing.T) {
	// spec.layers = [premium], effective = [premium] → symDiff=0, score=1
	score := dedupScore([]string{"premium"}, []string{"premium"})
	assert.Equal(t, 1, score)
}

func TestDedupScore_BaseMismatch(t *testing.T) {
	// spec.layers = [], effective = [premium] → symDiff=1, score=101
	score := dedupScore(nil, []string{"premium"})
	assert.Equal(t, 101, score)
}

func TestDedupScore_BaseNoLayers(t *testing.T) {
	// spec.layers = [], effective = [] → symDiff=0, score=0
	score := dedupScore(nil, nil)
	assert.Equal(t, 0, score)
}

func TestDedupScore_ExtraLayer(t *testing.T) {
	// spec.layers = [european], effective = [european] → symDiff=0, score=1
	score := dedupScore([]string{"european"}, []string{"european"})
	assert.Equal(t, 1, score)
}

func TestDedupScore_RecipeEmbedded_PremiumWins(t *testing.T) {
	// Recipe embeds premium:
	// premium spec: spec.layers=[premium], effective=[premium] → score=1
	// base spec: spec.layers=[], effective=[premium] → score=101
	premiumScore := dedupScore([]string{"premium"}, []string{"premium"})
	baseScore := dedupScore(nil, []string{"premium"})
	assert.Less(t, premiumScore, baseScore, "premium should win over base")
}

func TestDedupScore_HardCoded_BaseWins(t *testing.T) {
	// Hard-coded plan (layers don't affect anything):
	// base spec: spec.layers=[], effective=[] → score=0
	// european spec: spec.layers=[european], effective=[european] → score=1
	baseScore := dedupScore(nil, nil)
	europeanScore := dedupScore([]string{"european"}, []string{"european"})
	assert.Less(t, baseScore, europeanScore, "base should win over european")
}

// --- deduplicateSpecs tests ---

func testRunContext(t *testing.T) *runContext {
	t.Helper()
	g, err := graph.ParseFile("testdata/test_graph.yaml")
	require.NoError(t, err)
	registry := adapter.NewRegistry()
	_, err = adapter.LoadTemplates("testdata/templates", registry)
	require.NoError(t, err)
	// A "european" layer that sets input1; plans that pin input1 are unaffected.
	layersDir := t.TempDir()
	writeFile(t, filepath.Join(layersDir, "european.yaml"), "name: european\ninputs:\n  input1: bonjour\n")
	return &runContext{
		Graph:     g,
		Registry:  registry,
		GraphDir:  "testdata",
		LayersDir: layersDir,
	}
}

func TestDeduplicateSpecs_NoDuplicates(t *testing.T) {
	planDir := t.TempDir()
	writeFile(t, filepath.Join(planDir, "alpha.yaml"),
		"execution:\n  steps:\n    - node: testNode\n      values:\n        input1: hello\n")
	writeFile(t, filepath.Join(planDir, "beta.yaml"),
		"execution:\n  steps:\n    - node: testNode\n      values:\n        input1: world\n")

	rctx := testRunContext(t)
	specs := []batchRunSpec{
		{entry: config.PlanEntry{Name: "alpha.yaml", FullPath: filepath.Join(planDir, "alpha.yaml")}, layers: nil},
		{entry: config.PlanEntry{Name: "beta.yaml", FullPath: filepath.Join(planDir, "beta.yaml")}, layers: nil},
	}

	result, err := deduplicateSpecs(rctx, specs)
	require.NoError(t, err)
	assert.Len(t, result.specs, 2, "no duplicates should be removed")
	assert.Empty(t, result.skipped)
}

func TestDeduplicateSpecs_IdenticalPermutations(t *testing.T) {
	planDir := t.TempDir()
	// Same plan, same values — two permutations that produce identical instantiated plans
	writeFile(t, filepath.Join(planDir, "plan.yaml"),
		"execution:\n  steps:\n    - node: testNode\n      values:\n        input1: fixed\n")

	rctx := testRunContext(t)
	specs := []batchRunSpec{
		{entry: config.PlanEntry{Name: "plan.yaml", FullPath: filepath.Join(planDir, "plan.yaml")}, layers: nil, permutation: "(base)"},
		{entry: config.PlanEntry{Name: "plan.yaml", FullPath: filepath.Join(planDir, "plan.yaml")}, layers: []string{"european"}, permutation: "european"},
	}

	result, err := deduplicateSpecs(rctx, specs)
	require.NoError(t, err)
	assert.Len(t, result.specs, 1, "should keep one canonical spec")
	assert.Len(t, result.skipped, 1, "should skip one duplicate")

	// Base should win because hard-coded plan: base score=0 < european score=1
	assert.Equal(t, "(base)", result.specs[0].permutation)
	assert.Contains(t, result.skipped[0].duplicateOf, "(base)")
}

func TestDeduplicateSpecs_DifferentFiles_NeverDeduped(t *testing.T) {
	planDir := t.TempDir()
	// Two different files with identical content
	content := "execution:\n  steps:\n    - node: testNode\n      values:\n        input1: same\n"
	writeFile(t, filepath.Join(planDir, "alpha.yaml"), content)
	writeFile(t, filepath.Join(planDir, "beta.yaml"), content)

	rctx := testRunContext(t)
	specs := []batchRunSpec{
		{entry: config.PlanEntry{Name: "alpha.yaml", FullPath: filepath.Join(planDir, "alpha.yaml")}, layers: nil, permutation: "(base)"},
		{entry: config.PlanEntry{Name: "beta.yaml", FullPath: filepath.Join(planDir, "beta.yaml")}, layers: nil, permutation: "(base)"},
	}

	result, err := deduplicateSpecs(rctx, specs)
	require.NoError(t, err)
	assert.Len(t, result.specs, 2, "different plan files should never be deduped against each other")
	assert.Empty(t, result.skipped)
}

func TestDeduplicateSpecs_ParseError_IncludedAsUnique(t *testing.T) {
	planDir := t.TempDir()
	writeFile(t, filepath.Join(planDir, "good.yaml"),
		"execution:\n  steps:\n    - node: testNode\n      values:\n        input1: hello\n")
	writeFile(t, filepath.Join(planDir, "bad.yaml"), "this is not valid yaml: [[[")

	rctx := testRunContext(t)
	specs := []batchRunSpec{
		{entry: config.PlanEntry{Name: "good.yaml", FullPath: filepath.Join(planDir, "good.yaml")}, layers: nil},
		{entry: config.PlanEntry{Name: "bad.yaml", FullPath: filepath.Join(planDir, "bad.yaml")}, layers: nil},
	}

	result, err := deduplicateSpecs(rctx, specs)
	require.NoError(t, err)
	assert.Len(t, result.specs, 2, "error specs should be included as unique")
	assert.Empty(t, result.skipped)
}

func TestDeduplicateSpecs_MultipleGroups(t *testing.T) {
	planDir := t.TempDir()
	// Plan A: has fixed values, layers don't affect it → duplicates across permutations
	writeFile(t, filepath.Join(planDir, "planA.yaml"),
		"execution:\n  steps:\n    - node: testNode\n      values:\n        input1: fixed\n")
	// Plan B: also has fixed values
	writeFile(t, filepath.Join(planDir, "planB.yaml"),
		"execution:\n  steps:\n    - node: testNode\n      values:\n        input1: also-fixed\n")

	rctx := testRunContext(t)
	specs := []batchRunSpec{
		{entry: config.PlanEntry{Name: "planA.yaml", FullPath: filepath.Join(planDir, "planA.yaml")}, layers: nil, permutation: "(base)"},
		{entry: config.PlanEntry{Name: "planA.yaml", FullPath: filepath.Join(planDir, "planA.yaml")}, layers: []string{"european"}, permutation: "european"},
		{entry: config.PlanEntry{Name: "planB.yaml", FullPath: filepath.Join(planDir, "planB.yaml")}, layers: nil, permutation: "(base)"},
		{entry: config.PlanEntry{Name: "planB.yaml", FullPath: filepath.Join(planDir, "planB.yaml")}, layers: []string{"european"}, permutation: "european"},
	}

	result, err := deduplicateSpecs(rctx, specs)
	require.NoError(t, err)
	assert.Len(t, result.specs, 2, "should keep one canonical per plan")
	assert.Len(t, result.skipped, 2, "should skip one duplicate per plan")
}

// --- Shuffle tests ---

func TestShuffleDeterministic(t *testing.T) {
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"result": "ok"})
	}))
	defer apiServer.Close()

	planDir := t.TempDir()
	for _, name := range []string{"alpha", "beta", "gamma", "delta", "epsilon"} {
		writeFile(t, filepath.Join(planDir, name+".yaml"),
			"execution:\n  steps:\n    - node: testNode\n      values:\n        input1: "+name+"\n")
	}

	envFile := writeTestEnv(t, "none", apiServer.URL)

	runOnce := func(seed int64) []string {
		outputDir := filepath.Join(t.TempDir(), "runs")
		res := batchCommand(context.Background(), &batchArgs{
			runArgs: runArgs{
				EnvPath:       envFile,
				GraphPath:     "testdata/test_graph.yaml",
				TemplatesPath: "testdata/templates",
				OutputDir:     outputDir,
			},
			PlanDirs: []string{planDir},
			Shuffle:  true,
			Seed:     seed,
		}, io.Discard)
		require.NotNil(t, res.summary)
		var names []string
		for _, r := range res.summary.Runs {
			names = append(names, r.PlanName)
		}
		return names
	}

	order1 := runOnce(42)
	order2 := runOnce(42)
	assert.Equal(t, order1, order2, "same seed should produce same order")
}

func TestShuffleDifferentFromOriginal(t *testing.T) {
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"result": "ok"})
	}))
	defer apiServer.Close()

	planDir := t.TempDir()
	// Use enough plans that the probability of shuffle matching alphabetical is negligible
	for _, name := range []string{"alpha", "beta", "gamma", "delta", "epsilon", "zeta", "eta", "theta"} {
		writeFile(t, filepath.Join(planDir, name+".yaml"),
			"execution:\n  steps:\n    - node: testNode\n      values:\n        input1: "+name+"\n")
	}

	envFile := writeTestEnv(t, "none", apiServer.URL)

	// Unshuffled order (alphabetical)
	outputDir1 := filepath.Join(t.TempDir(), "runs")
	unshuffled := batchCommand(context.Background(), &batchArgs{
		runArgs: runArgs{
			EnvPath:       envFile,
			GraphPath:     "testdata/test_graph.yaml",
			TemplatesPath: "testdata/templates",
			OutputDir:     outputDir1,
		},
		PlanDirs: []string{planDir},
	}, io.Discard)
	require.NotNil(t, unshuffled.summary)
	var origOrder []string
	for _, r := range unshuffled.summary.Runs {
		origOrder = append(origOrder, r.PlanName)
	}

	// Shuffled order with a fixed seed
	outputDir2 := filepath.Join(t.TempDir(), "runs")
	shuffled := batchCommand(context.Background(), &batchArgs{
		runArgs: runArgs{
			EnvPath:       envFile,
			GraphPath:     "testdata/test_graph.yaml",
			TemplatesPath: "testdata/templates",
			OutputDir:     outputDir2,
		},
		PlanDirs: []string{planDir},
		Shuffle:  true,
		Seed:     12345,
	}, io.Discard)
	require.NotNil(t, shuffled.summary)
	var shuffledOrder []string
	for _, r := range shuffled.summary.Runs {
		shuffledOrder = append(shuffledOrder, r.PlanName)
	}

	assert.NotEqual(t, origOrder, shuffledOrder, "shuffled order should differ from alphabetical")
	// Same plans, just different order
	assert.ElementsMatch(t, origOrder, shuffledOrder, "should contain the same plans")
}

// TestShuffleWithoutSeedReplaysWithTheOneItLogs checks that a shuffle without
// --seed picks one seed for the order and the runs, and reports it, so passing
// it back replays both.
func TestShuffleWithoutSeedReplaysWithTheOneItLogs(t *testing.T) {
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"result": "ok"})
	}))
	defer apiServer.Close()

	planDir := t.TempDir()
	for _, name := range []string{"alpha", "beta", "gamma", "delta", "epsilon", "zeta"} {
		writeFile(t, filepath.Join(planDir, name+".yaml"),
			"execution:\n  steps:\n    - node: testNode\n      values:\n        input1: "+name+"\n")
	}
	envFile := writeTestEnv(t, "none", apiServer.URL)
	run := func(seed int64) *batchResult {
		res := batchCommand(context.Background(), &batchArgs{
			runArgs:  runArgs{EnvPath: envFile, GraphPath: "testdata/test_graph.yaml", TemplatesPath: "testdata/templates", OutputDir: filepath.Join(t.TempDir(), "runs")},
			PlanDirs: []string{planDir},
			Shuffle:  true,
			Seed:     seed,
		}, io.Discard)
		require.NotNil(t, res.summary)
		return res
	}
	order := func(res *batchResult) []string {
		var names []string
		for _, r := range res.summary.Runs {
			names = append(names, r.PlanName)
		}
		return names
	}

	first := run(0)
	require.NotZero(t, first.summary.Seed, "the seed the shuffle picked is reported")
	again := run(first.summary.Seed)
	assert.Equal(t, order(first), order(again))

	batch, err := archive.ReadBatch(filepath.Join(first.batchDir, "batch.json"))
	require.NoError(t, err)
	assert.Equal(t, first.summary.Seed, batch.Metadata.Seed)
}

// --- Helpers ---

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	dir := filepath.Dir(path)
	require.NoError(t, os.MkdirAll(dir, 0755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0644))
}

func TestRunSeed(t *testing.T) {
	base := runSeed(7, "plans/smoke.yaml", "")
	assert.Equal(t, base, runSeed(7, "plans/smoke.yaml", ""), "stable for the same run")
	assert.NotEqual(t, base, runSeed(8, "plans/smoke.yaml", ""), "the batch seed changes it")
	assert.NotEqual(t, base, runSeed(7, "plans/other.yaml", ""), "each plan gets its own")
	assert.NotEqual(t, base, runSeed(7, "plans/smoke.yaml", "eu"), "each permutation gets its own")
	assert.Less(t, base, uint64(1)<<53)
	assert.NotZero(t, base, "0 reads as no seed")
}

func TestSpecRunContext_Seed(t *testing.T) {
	spec := batchRunSpec{entry: config.PlanEntry{Name: "us/smoke.yaml", FullPath: "/home/ci/x/plans/us/smoke.yaml"}, layers: []string{"eu"}}
	assert.Nil(t, specRunContext(&runContext{}, spec, 0).Seed, "no batch seed leaves each run to pick one")
	got := specRunContext(&runContext{}, spec, 7)
	require.NotNil(t, got.Seed)
	assert.Equal(t, runSeed(7, "us/smoke.yaml", ""), *got.Seed)
	assert.Equal(t, []string{"eu"}, got.Layers)
	assert.Equal(t, "us/smoke", got.PlanName)

	elsewhere := spec
	elsewhere.entry.FullPath = "/Users/me/x/plans/us/smoke.yaml"
	assert.Equal(t, *got.Seed, *specRunContext(&runContext{}, elsewhere, 7).Seed, "the same seed in any checkout")
}

func TestIsRetryable_FuzzFindingIsNotRetried(t *testing.T) {
	assert.True(t, isRetryable(&runResult{outcome: engine.OutcomeFailed}))
	assert.False(t, isRetryable(&runResult{outcome: engine.OutcomeFailed, fuzzFailed: true}))
}

func TestSaveFuzzFindings_PlanNameKeepsSubdirectoriesApart(t *testing.T) {
	dir := t.TempDir()
	p := &plan.Plan{Metadata: plan.Metadata{GraphVersion: "1.0.0"}, Execution: plan.Execution{Steps: []plan.Step{{ID: "add", Node: "addItem"}}}}
	result := &engine.RunResult{Steps: []engine.StepResult{{Fuzz: &engine.FuzzResult{
		Case:    plan.FuzzCase{ID: "quantity.zero", Mode: plan.FuzzNegative, Input: "quantity", Value: 0, Target: "add"},
		Finding: engine.FindingServerError, Fails: true,
	}}}}
	var all []string
	for _, name := range []string{"us/smoke", "eu/smoke"} {
		paths, err := saveFuzzFindings(p, result, fuzzSaveOptions{Dir: dir, PlanPath: "/x/plans/" + name + ".yaml", PlanName: name})
		require.NoError(t, err)
		all = append(all, paths...)
	}
	require.Len(t, all, 2)
	assert.NotEqual(t, all[0], all[1])
	assert.Equal(t, "us-smoke--add--quantity.zero.yaml", filepath.Base(all[0]))
}

// TestSaveFuzzFindings_JudgedAsTheRunJudged checks that a saved case keeps
// the accepted statuses, scope, and fail list its target ran with, so the
// regression plan passes once the API is fixed.
func TestSaveFuzzFindings_JudgedAsTheRunJudged(t *testing.T) {
	dir := t.TempDir()
	p := &plan.Plan{Metadata: plan.Metadata{GraphVersion: "1.0.0"}, Execution: plan.Execution{Steps: []plan.Step{{ID: "add", Node: "addItem"}}}}
	result := &engine.RunResult{
		Steps: []engine.StepResult{{Fuzz: &engine.FuzzResult{
			Case:    plan.FuzzCase{ID: "quantity.at-min", Mode: plan.FuzzPositive, Input: "quantity", Value: 1, Target: "add"},
			Finding: engine.FindingRejectedValid, Fails: true,
		}}},
		FuzzTargets: map[string]plan.FuzzSettings{"add": {Scope: plan.FuzzScopeIsolated, Fail: []string{engine.FindingRejectedValid},
			Accept: plan.ExpectedStatuses{{Code: 409}}}},
	}
	paths, err := saveFuzzFindings(p, result, fuzzSaveOptions{Dir: dir, PlanPath: "/x/plans/smoke.yaml"})
	require.NoError(t, err)
	require.Len(t, paths, 1)
	saved, err := plan.ParseFile(paths[0])
	require.NoError(t, err)
	block := saved.Execution.Steps[0].FuzzSettings
	require.NotNil(t, block)
	assert.Equal(t, plan.ExpectedStatuses{{Code: 409}}, block.Accept)
	assert.Equal(t, plan.FuzzScopeIsolated, block.Scope)
	assert.Equal(t, []string{engine.FindingRejectedValid}, block.Fail)
}
