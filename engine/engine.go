package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gburgyan/aat/adapter"
	"github.com/gburgyan/aat/domain"
	"github.com/gburgyan/aat/graph"
	"github.com/gburgyan/aat/graph/oas"
	"github.com/gburgyan/aat/internal/predicate"
	"github.com/gburgyan/aat/plan"
	"github.com/gburgyan/aat/validate"
)

// Engine orchestrates plan execution against a graph using adapters.
type Engine struct {
	graph    *graph.Graph
	registry *adapter.Registry
	router   *ExecutorRouter

	// ContinueOnAssertionFailure controls whether execution continues after
	// a step's mechanical assertions fail. When false (default), assertion
	// failure stops execution and triggers cleanup. When true, the outcome
	// is set to Failed but subsequent steps still execute.
	ContinueOnAssertionFailure bool

	// KB is the optional domain knowledge base (used for prompt context, not execution).
	KB *domain.KnowledgeBase

	// Now supplies the clock a knownIssue's expiry is judged against. Nil
	// means time.Now; tests set it to pin a date.
	Now func() time.Time

	// Observer receives real-time progress events during execution.
	// Nil means no notifications (zero overhead).
	Observer ProgressObserver

	// layeredDefaults holds data-layer overrides for graph input defaults.
	// Keyed by "nodeName.inputName". When set, these take priority over
	// graph-level defaults during plan instantiation.
	layeredDefaults map[string]*graph.InputDefault

	// envValues holds project-level values from env.yaml, available via {{env.KEY}}.
	// OS environment variables take priority over these values.
	envValues map[string]string

	// OAS runtime validation
	oasCache  *oas.SpecCache // nil = disabled
	graphOAS  string         // graph-level default OAS path
	oasStrict bool           // when true, OAS errors fail the step

	// pacer spaces the starts of requests; nil means no pacing.
	pacer *Pacer

	// plan is set during Run() for constraint-aware resolution.
	plan *plan.Plan

	// stopAfterStep, when non-empty, halts execution after the step whose
	// StepID() matches completes successfully. Cleanup is intentionally skipped
	// so created resources stay alive for an external harness to consume.
	stopAfterStep string

	// seed is the seed WithSeed set; seedSet says whether it was called. Run
	// picks a seed when it was not.
	seed    uint64
	seedSet bool
	// draws hands out each step's random source during Run; nil outside it.
	draws *stepDraws

	// fuzz, when set, adds fuzz cases to the plan; see WithFuzz.
	fuzz *FuzzConfig
	// fuzzCapped is set during Run when --fuzz-cases dropped cases, so the
	// seed chose which ran.
	fuzzCapped bool
	// fuzzJudge holds each fuzz target's fail list and accepted statuses
	// during Run, by target step ID.
	fuzzJudge map[string]fuzzJudging
	// fuzzRun tracks each fuzz target's setup copies during Run.
	fuzzRun *fuzzRunState
}

// NewEngine creates an Engine with the given dependencies.
// The router handles per-node executor/config resolution.
func NewEngine(g *graph.Graph, registry *adapter.Registry, router *ExecutorRouter) *Engine {
	return &Engine{
		graph:    g,
		registry: registry,
		router:   router,
	}
}

// WithDomain sets the domain knowledge base and returns the engine for chaining.
func (e *Engine) WithDomain(kb *domain.KnowledgeBase) *Engine {
	e.KB = kb
	return e
}

// WithProgress sets the progress observer and returns the engine for chaining.
func (e *Engine) WithProgress(obs ProgressObserver) *Engine {
	e.Observer = obs
	return e
}

// WithLayers sets data-layer overrides for graph input defaults.
func (e *Engine) WithLayers(ld map[string]*graph.InputDefault) *Engine {
	e.layeredDefaults = ld
	return e
}

// WithEnvValues sets project-level env values (from env.yaml) that are available
// via {{env.KEY}} expressions. OS environment variables take priority.
func (e *Engine) WithEnvValues(values map[string]string) *Engine {
	e.envValues = values
	return e
}

// WithStopAfter halts execution after the step whose StepID() equals stepID
// completes successfully. Cleanup is skipped so resources created up to that
// point stay alive for an external harness to consume. An empty stepID disables
// the checkpoint (the plan runs to completion as normal).
func (e *Engine) WithStopAfter(stepID string) *Engine {
	e.stopAfterStep = stepID
	return e
}

// WithOASSpecs enables runtime OAS validation for steps that have OAS refs.
// When strict is true, OAS validation errors cause step failure.
func (e *Engine) WithOASSpecs(cache *oas.SpecCache, graphOAS string, strict bool) *Engine {
	e.oasCache = cache
	e.graphOAS = graphOAS
	e.oasStrict = strict
	return e
}

// Run executes a plan: validates, sorts steps topologically, runs each in order,
// and executes cleanup on completion.
func (e *Engine) Run(ctx context.Context, p *plan.Plan) (result *RunResult) {
	// Time the run and fire OnRunComplete on every exit path.
	start := time.Now()
	defer func() {
		if result == nil {
			return
		}
		result.StartTime = start
		result.Duration = time.Since(start)
		if e.Observer != nil {
			e.Observer.OnRunComplete(result)
		}
	}()

	// 1. Instantiate + validate: merge graph defaults (with layers), inject deps, validate
	instantiatedPlan, err := plan.InstantiateAndValidateWithLayers(p, e.graph, e.layeredDefaults)
	if err != nil {
		return &RunResult{Outcome: OutcomeError, Error: err}
	}

	// The seed the run's pool picks, random selections, and capped fuzz cases
	// are drawn from
	seed := e.seed
	if !e.seedSet {
		seed = NewRunSeed()
	}

	// 1b. Fuzz cases become sibling steps of the steps they target
	e.fuzzCapped = false
	e.fuzzRun = newFuzzRunState()
	if e.fuzz != nil || planFuzzes(instantiatedPlan) {
		if err := e.expandFuzz(instantiatedPlan, seed); err != nil {
			return &RunResult{Outcome: OutcomeError, Error: err, InstantiatedPlan: instantiatedPlan, Seed: seed}
		}
	}

	// 2. Topological sort
	sorted, err := TopologicalSort(instantiatedPlan.Execution.Steps)
	if err != nil {
		return &RunResult{Outcome: OutcomeError, Error: err, InstantiatedPlan: instantiatedPlan}
	}

	// 2b. Validate the stop-after step exists, if set, so a typo fails fast
	// instead of silently running the whole plan.
	if e.stopAfterStep != "" {
		if err := stopAfterError(e.stopAfterStep, sorted); err != nil {
			return &RunResult{Outcome: OutcomeError, Error: err, InstantiatedPlan: instantiatedPlan}
		}
	}

	// 3. Validate each node's protocol against its template's. This comes
	// before the output check because a node pointed at a template of the
	// wrong protocol trips that one too, and the mismatch is the root cause.
	// It also means a mismatched project fails before the first step creates
	// anything, rather than part-way through.
	if err := ValidateNodeProtocolsForPlan(e.graph, e.registry, instantiatedPlan).Err(); err != nil {
		return &RunResult{Outcome: OutcomeError, Error: err, InstantiatedPlan: instantiatedPlan}
	}

	// 3b. Validate adapter outputs match graph declarations (only for plan-used nodes)
	if err := ValidateAdapterOutputsForPlan(e.graph, e.registry, instantiatedPlan); err != nil {
		return &RunResult{Outcome: OutcomeError, Error: err, InstantiatedPlan: instantiatedPlan}
	}

	// 3c. Validate template required placeholders vs optional graph inputs
	if err := ValidateTemplateInputsForPlan(e.graph, e.registry, instantiatedPlan); err != nil {
		return &RunResult{Outcome: OutcomeError, Error: err, InstantiatedPlan: instantiatedPlan}
	}

	// 4. Set plan for constraint-aware resolution, and the seed the run's
	// pool picks and random selections are drawn from
	e.plan = instantiatedPlan
	e.draws = newStepDraws(seed)
	defer func() {
		e.plan = nil
		e.draws = nil
		if result != nil {
			result.Seed = seed
			result.FuzzCapped = e.fuzzCapped
			if e.fuzzRun != nil {
				result.FuzzWarnings = e.fuzzRun.warnings
				result.FuzzTargets = e.fuzzRun.settings
			}
		}
	}()

	state := NewRunState()
	cleanupStack := &CleanupStack{}
	var stepResults []StepResult
	outcome := OutcomePassed
	kiLog := newKnownIssueLog()
	// failedSetup maps a fuzz case's step to why its copy of the setup failed;
	// the rest of that case is not sent.
	failedSetup := map[string]string{}
	copiesSkipped := 0
	defer func() {
		if result != nil {
			result.FuzzCopiesSkipped = copiesSkipped
		}
	}()
	verificationSteps := plan.VerificationSteps(instantiatedPlan, e.graph, e.layeredDefaults)
	// Progress counts the steps a reader follows: the plan's own, its fuzz
	// cases, and its verification steps. A copy of a setup step made for a
	// fuzz case has no number of its own, since most are reused or hidden: it
	// takes the number of the step after it, the case it was made for.
	counted := 0
	for _, step := range sorted {
		if step.FuzzSetup == "" {
			counted++
		}
	}
	total := counted + len(verificationSteps)
	position := 0

	if e.Observer != nil {
		e.Observer.OnRunStart(total)
	}

	// The plan's own steps run first, then its verification steps, then the
	// fuzz cases that run on copies of their target's setup (see runOrder), so
	// a long run of cases never holds up the plan. Once the plan has ended,
	// on a failure or at a checkpoint, the rest of it is not sent, but the
	// cases of every target that got through still are.
	queue := e.fuzzRun.runOrder(sorted)
	var end *runEnd
	verified := false
	var verErr error
	// verify runs the verification steps, unless the plan ended early. It
	// returns false when the run was interrupted.
	verify := func() bool {
		verified = true
		if end != nil {
			return true
		}
		verResults, verOutcome, err := e.runVerification(ctx, verificationSteps, state, position, total)
		stepResults = append(stepResults, verResults...)
		position += len(verResults)
		if verOutcome == OutcomeError && ctx.Err() != nil {
			return false
		}
		if verOutcome != OutcomePassed {
			outcome = verOutcome
		}
		verErr = err
		return true
	}

	for idx := 0; idx < len(queue); idx++ {
		step := queue[idx]
		after := e.fuzzRun.runsAfterPlan(step)
		if after {
			if g := e.fuzzRun.targetOf(step); g == nil || !g.passed {
				continue
			}
		} else if end != nil {
			continue
		}
		if ctx.Err() != nil {
			return e.abortedResult(ctx, instantiatedPlan, cleanupStack, state, stepResults)
		}
		if after && !verified && !verify() {
			return e.abortedResult(ctx, instantiatedPlan, cleanupStack, state, stepResults)
		}
		i := position
		if step.FuzzSetup == "" {
			position++
		}

		node, ok := e.graph.Nodes[step.Node]
		if !ok {
			return &RunResult{
				Outcome:          OutcomeError,
				Steps:            stepResults,
				Error:            fmt.Errorf("node %q not found in graph", step.Node),
				InstantiatedPlan: instantiatedPlan,
			}
		}

		// Apply overlay expectFailure when the plan step doesn't declare one.
		if step.ExpectFailure == nil {
			if _, ef := e.router.ResolveValueOverride(step.Node); ef != nil {
				step.ExpectFailure = ef
			}
		}

		// A fuzz setup copy is reused while the target's cases have left the
		// live copy as it was, and isn't sent once the target's setup has
		// failed too often.
		caseID := step.FuzzSetup
		if step.Fuzz != nil {
			caseID = step.StepID()
		}
		if step.FuzzSetup != "" && failedSetup[caseID] == "" {
			reused, reason := e.fuzzRun.beforeSetupCopy(step, state)
			if reason != "" {
				failedSetup[caseID] = reason
			}
			if reused {
				copiesSkipped++
				continue
			}
		}

		// A fuzz case whose setup failed is not sent, nor is the rest of its
		// setup; only the case itself is reported.
		if reason := failedSetup[caseID]; reason != "" {
			if step.Fuzz == nil {
				copiesSkipped++
				continue
			}
			skipped := StepResult{StepID: step.StepID(), Node: step.Node, Error: fmt.Errorf("not sent: %s", reason), StartTime: time.Now()}
			skipped.Fuzz = e.judgeFuzz(step, node, &skipped)
			skipped.Fuzz.Setup = SetupFailed
			skipped.Fuzz.Stale = e.fuzzRun.stale[step.StepID()]
			stepResults = append(stepResults, skipped)
			if e.Observer != nil {
				e.Observer.OnStepStart(i, total, step)
				e.Observer.OnStepComplete(i, total, skipped)
			}
			continue
		}

		if e.Observer != nil {
			e.Observer.OnStepStart(i, total, step)
		}

		stepResult := e.executeStepWithTracking(ctx, step, node, state)
		stepResult.FuzzSetup = step.FuzzSetup

		// expectFailure is resolved before anything is displayed or decided,
		// a fuzz setup copy's failure included, because whether the step failed
		// at all depends on it.
		if stepResult.Error == nil && step.ExpectFailure != nil {
			// The status matched is the one the response stands for: an error
			// a 200's body reports counts as the status its rule gives it.
			status, name := stepResult.FailureStatus()
			efr := &ExpectFailureResult{
				ExpectedStatuses: step.ExpectFailure.Status,
				ActualStatus:     status,
				ActualName:       name,
				Description:      step.ExpectFailure.Description,
			}
			// A gRPC step is matched by status name when the plan wrote one,
			// so that codes sharing an HTTP status stay distinguishable.
			efr.Passed = step.ExpectFailure.Status.Matches(status, name)
			stepResult.ExpectFailure = efr
		}

		// A copy of a setup step made for a fuzz case ends that case when it
		// fails, not the run: the case says nothing about the target then. A
		// failure a knownIssue lets the happy path carry on past is passed over
		// on the copy too.
		if step.FuzzSetup != "" && (stepResult.Error != nil || e.stepFailed(step, &stepResult)) && !e.coverSetupFailure(instantiatedPlan, step, &stepResult) {
			if stepResult.Error != nil && ctx.Err() != nil {
				stepResults = append(stepResults, stepResult)
				return e.abortedResult(ctx, instantiatedPlan, cleanupStack, state, stepResults)
			}
			stepResult.FuzzSetupFailed = true
			failedSetup[step.FuzzSetup] = fmt.Sprintf("its copy of setup step %s failed", step.StepID())
			e.fuzzRun.setupCopyFailed(step)
			// One that failed only its checks may still have created something;
			// one whose body says it failed did not, as on the happy path. One
			// refused may have, when its template says where.
			if stepResult.Error == nil && stepResult.StatusCode < 400 && stepResult.ResponseBodyError == nil && node.Cleanup.Node != "" {
				if stepResult.Outputs != nil {
					state.StoreOutputs(step.StepID(), stepResult.Outputs)
				}
				cleanupStack.Push(CleanupEntry{NodeName: node.Cleanup.Node, ForNode: node.Name, ForStep: step.StepID()})
			}
			keepRefusedResource(step, node, &stepResult, state, cleanupStack)
			stepResults = append(stepResults, stepResult)
			if e.Observer != nil {
				e.Observer.OnStepComplete(i, total, stepResult)
			}
			continue
		}

		if step.FuzzSetup != "" {
			e.fuzzRun.setupCopySent(step)
		} else if step.Fuzz == nil {
			e.fuzzRun.targetRan(step, &stepResult)
		}

		// A fuzz step never ends the run: its finding is recorded, and fails
		// the outcome when the configuration says it does.
		if step.Fuzz != nil {
			if stepResult.Error != nil && ctx.Err() != nil {
				stepResults = append(stepResults, stepResult)
				return e.abortedResult(ctx, instantiatedPlan, cleanupStack, state, stepResults)
			}
			// A reused setup that turned out to be used up is built afresh
			// and the case sent again: its copies and the case go next, the
			// copies no longer skipped, and the case keeps its number.
			if copies := e.fuzzRun.rebuild(step, &stepResult); copies != nil {
				queue = slices.Insert(queue, idx+1, append(copies, queue[idx])...)
				copiesSkipped -= len(copies)
				position--
				continue
			}
			stepResult.Fuzz = e.judgeFuzz(step, node, &stepResult)
			stepResult.Fuzz.Setup = e.fuzzRun.caseSetup[step.StepID()]
			stepResult.Fuzz.Stale = e.fuzzRun.stale[step.StepID()]
			e.fuzzRun.caseJudged(step, &stepResult)
			if stepResult.Fuzz.Fails && outcome == OutcomePassed {
				outcome = OutcomeFailed
			}
			// A case the API accepted may have created something to clean up,
			// and the cleanup reads the step's outputs: without them it has
			// nothing to name the resource by. So may one it refused, when
			// the template says where the error body holds it.
			if stepResult.Response != nil && stepResult.StatusCode < 400 && stepResult.ResponseBodyError == nil && stepResult.OutputsError == "" {
				if stepResult.Outputs != nil {
					state.StoreOutputs(step.StepID(), stepResult.Outputs)
				}
				if node.Cleanup.Node != "" {
					cleanupStack.Push(CleanupEntry{NodeName: node.Cleanup.Node, ForNode: node.Name, ForStep: step.StepID()})
				}
			}
			keepRefusedResource(step, node, &stepResult, state, cleanupStack)
			stepResults = append(stepResults, stepResult)
			if e.Observer != nil {
				e.Observer.OnStepComplete(i, total, stepResult)
			}
			continue
		}

		// A knownIssue is resolved next, so the progress line, the archive,
		// and the run's outcome all reflect one decision rather than three.
		// A transport error is never covered: infrastructure is not a defect
		// somebody else is going to fix by a date.
		suppressed := false
		if step.FuzzSetup != "" {
			// A copy's entry was settled above, without the log: the step it
			// copies answers for the defect.
			suppressed = stepResult.KnownIssue != nil && stepResult.KnownIssue.Applied
		} else if stepResult.Error == nil {
			if ki, active := e.knownIssueFor(instantiatedPlan, step); ki != nil {
				failed := e.stepFailed(step, &stepResult)
				switch {
				case failed && active:
					kiLog.suppress(step, &stepResult, ki)
					suppressed = true
				case failed:
					kiLog.expired(&stepResult, ki)
				case active:
					kiLog.resolve(step, &stepResult, ki)
				}
			}
		}

		stepResults = append(stepResults, stepResult)

		if e.Observer != nil {
			e.Observer.OnStepComplete(i, total, stepResult)
		}

		if stepResult.Error != nil {
			// A step that failed because the run was interrupted, mid-request or
			// while waiting to retry, is an abort, not an infrastructure error.
			if ctx.Err() != nil {
				return e.abortedResult(ctx, instantiatedPlan, cleanupStack, state, stepResults)
			}
			outcome = OutcomeError
			end = &runEnd{err: fmt.Errorf("step %s: %w", stepRef(step), stepResult.Error)}
			continue
		}

		// Handle expectFailure steps: inverted success/failure logic
		if step.ExpectFailure != nil {
			efr := stepResult.ExpectFailure

			if efr.Passed {
				// Expected failure occurred — this is a PASS. A refusal
				// creates nothing, so no outputs are stored and no cleanup
				// pushed, unless the template says where the error body holds
				// what it created all the same.
				// Mechanical assertions still ran in executeStepWith; check them.
				keepRefusedResource(step, node, &stepResult, state, cleanupStack)
				if stepResult.Validation != nil && !stepResult.Validation.Passed && !suppressed {
					outcome = OutcomeFailed
					if !e.ContinueOnAssertionFailure {
						end = &runEnd{err: withExpiry(&stepResult, fmt.Errorf("step %s failed mechanical validation", stepRef(step)))}
						continue
					}
				}
				e.fuzzRun.targetPassed(step)
				if e.atCheckpoint(step) {
					end = &runEnd{checkpoint: &step}
				}
				continue
			}

			// Unexpected success or wrong error code — FAIL. The run ends
			// either way; a known issue only keeps it out of the outcome. A
			// success may have created what the step expected to be refused,
			// so it stores its outputs and pushes its cleanup as on the happy
			// path: left behind, the resource would fail the next run.
			if stepResult.StatusCode < 400 && stepResult.ResponseBodyError == nil {
				if stepResult.Outputs != nil {
					state.StoreOutputs(step.StepID(), stepResult.Outputs)
				}
				if node.Cleanup.Node != "" {
					cleanupStack.Push(CleanupEntry{NodeName: node.Cleanup.Node, ForNode: node.Name, ForStep: step.StepID()})
				}
			}
			keepRefusedResource(step, node, &stepResult, state, cleanupStack)
			if suppressed {
				kiLog.endedEarly()
				end = &runEnd{}
				continue
			}
			outcome = OutcomeFailed
			end = &runEnd{err: withExpiry(&stepResult, fmt.Errorf("step %s: expected failure status %s but got %s", stepRef(step),
				strings.Join(step.ExpectFailure.Status.Strings(), ", "), unexpectedStatusText(&stepResult)))}
			continue
		}

		if stepResult.StatusCode >= 400 {
			// A refusal the plan didn't expect may still have created
			// something, which would otherwise outlive the run.
			keepRefusedResource(step, node, &stepResult, state, cleanupStack)
			if suppressed {
				kiLog.endedEarly()
				end = &runEnd{}
				continue
			}
			outcome = OutcomeFailed
			end = &runEnd{err: withExpiry(&stepResult, fmt.Errorf("step %s returned %s", stepRef(step), failureStatusText(stepResult.Response, stepResult.StatusCode)))}
			continue
		}

		// Check for response body errors (API returned 2xx but body indicates error)
		if stepResult.ResponseBodyError != nil {
			// Do NOT store outputs — error responses produce unreliable data
			// Do NOT push cleanup — failing node did not create a valid resource
			if suppressed {
				kiLog.endedEarly()
				end = &runEnd{}
				continue
			}
			outcome = OutcomeFailed
			end = &runEnd{err: withExpiry(&stepResult, fmt.Errorf("step %s: %s", stepRef(step), stepResult.ResponseBodyError.Summary()))}
			continue
		}

		// Store outputs keyed by step ID (supports step aliasing)
		if stepResult.Outputs != nil {
			state.StoreOutputs(step.StepID(), stepResult.Outputs)
		}

		// Push cleanup if node has one — done before assertion check because
		// the step executed successfully (HTTP-wise) and may have created resources.
		if node.Cleanup.Node != "" {
			cleanupStack.Push(CleanupEntry{
				NodeName: node.Cleanup.Node,
				ForNode:  node.Name,
				ForStep:  step.StepID(),
			})
		}

		// Strict OAS mode: a request or response that violates the spec fails
		// the step. Checked after the cleanup push because the API may have
		// accepted the request and created a resource.
		if err := e.oasStrictError(step, &stepResult); err != nil && !suppressed {
			outcome = OutcomeFailed
			end = &runEnd{err: withExpiry(&stepResult, err)}
			continue
		}

		// Run mechanical assertions if configured. The step stored its outputs
		// above, so a covered failure here lets the rest of the plan carry on
		// testing rather than stopping the run on a defect already accounted
		// for.
		if stepResult.Validation != nil && !stepResult.Validation.Passed && !suppressed {
			outcome = OutcomeFailed
			if !e.ContinueOnAssertionFailure {
				end = &runEnd{err: withExpiry(&stepResult, fmt.Errorf("step %s failed mechanical validation", stepRef(step)))}
				continue
			}
		}

		e.fuzzRun.targetPassed(step)
		if e.atCheckpoint(step) {
			end = &runEnd{checkpoint: &step}
		}
	}

	// Verification steps (read-only checks with their own assertions) run
	// here when no fuzz case came after the plan, then cleanup.
	if !verified && !verify() {
		return e.abortedResult(ctx, instantiatedPlan, cleanupStack, state, stepResults)
	}
	switch {
	case end != nil && end.checkpoint != nil:
		return e.checkpointResult(*end.checkpoint, stepResults, instantiatedPlan, outcome)
	case end != nil:
		return e.endRun(ctx, instantiatedPlan, cleanupStack, state, outcome, kiLog, stepResults, end.err)
	}
	return e.endRun(ctx, instantiatedPlan, cleanupStack, state, outcome, kiLog, stepResults, verErr)
}

// runEnd is how the plan's own steps ended before their last one: on an
// error, which is nil when a knownIssue covered the failure, or at the
// --stop-after checkpoint.
type runEnd struct {
	err        error
	checkpoint *plan.Step
}

// runCleanup executes cleanup after the main flow. A graph-level cleanup
// pairing runs from the FILO stack, once for each step that registered it, so
// the most recently created resource is released first and nothing is sent for
// a resource that was never created. A cleanup step that succeeds is followed,
// depth-first, by its own node's cleanup pairing, if it has one. A plan-level
// cleanup step (execution.cleanup) whose node is a pairing for a step in the
// plan, or in the chain of one, does not run on its own: its runOn decides
// whether that node runs from the stack or the chain. Other plan-level cleanup
// steps run first, in declaration order, honoring runOn
// (always/success/failure). Cleanup inputs are matched by output name, starting
// with the cleanup steps before it in its chain and then the step that
// registered the entry. Cleanup failures are recorded but never change the run
// outcome. A registered pairing that is no longer needed is skipped and returned
// in the second result: a later main step already released its resource, or its
// when condition is false (see cleanupSkip). steps are the run's step results so
// far; its verification steps never release a cleanup.
func (e *Engine) runCleanup(ctx context.Context, p *plan.Plan, cleanupStack *CleanupStack, state *RunState, outcome Outcome, steps []StepResult) ([]StepResult, []CleanupSkip) {
	paired := e.pairedCleanupNodes(p)
	var planEntries []CleanupEntry
	declared := make(map[string]bool) // paired nodes the plan lists as cleanup steps
	selected := make(map[string]bool) // declared nodes with a runOn that matches the outcome
	for _, cs := range p.Execution.Cleanup {
		matches := cleanupRunOnMatches(cs.RunOn, outcome)
		if paired[cs.Node] {
			declared[cs.Node] = true
			selected[cs.Node] = selected[cs.Node] || matches
			continue
		}
		if matches {
			planEntries = append(planEntries, CleanupEntry{NodeName: cs.Node})
		}
	}
	allow := func(node string) bool {
		return !declared[node] || selected[node]
	}
	cleanupStack.Filter(func(entry CleanupEntry) bool {
		return allow(entry.NodeName)
	})

	// total counts the entries that start a cleanup chain; chains add steps.
	total := len(planEntries) + cleanupStack.Len()
	if total == 0 {
		return nil, nil
	}
	if e.Observer != nil {
		e.Observer.OnCleanupStart(total)
	}

	// Cleanup must run even when the run's context is cancelled. After an
	// interrupt it gets abortedCleanupBudget, so a hung API cannot keep the
	// process alive.
	cleanupCtx := context.WithoutCancel(ctx)
	if outcome == OutcomeAborted {
		var cancel context.CancelFunc
		cleanupCtx, cancel = context.WithTimeout(cleanupCtx, abortedCleanupBudget)
		defer cancel()
	}

	// steps holds a result for each main step that ran, in plan order, and then
	// the verification results. A fuzz setup copy that was reused has no
	// result, so the main steps are told apart by ID, not counted off.
	planIDs := make(map[string]bool, len(p.Execution.Steps))
	for _, s := range p.Execution.Steps {
		planIDs[s.StepID()] = true
	}
	var mainSteps []StepResult
	for _, r := range steps {
		if planIDs[r.StepID] {
			mainSteps = append(mainSteps, r)
		}
	}
	run := newCleanupRun(e.planStepIDs(p), allow, mainSteps)
	results := make([]StepResult, 0, total)
	for _, entry := range planEntries {
		results = append(results, e.runCleanupChain(cleanupCtx, entry, "", nil, state, run)...)
	}
	results = append(results, e.runCleanupStack(cleanupCtx, cleanupStack, state, run)...)

	if e.Observer != nil {
		for i, cr := range results {
			e.Observer.OnCleanupStepComplete(i, len(results), cr)
		}
		if so, ok := e.Observer.(CleanupSkipObserver); ok {
			for _, skip := range run.skips {
				so.OnCleanupSkipped(skip)
			}
		}
	}
	return results, run.skips
}

// endRun runs cleanup for a run that ended with outcome and returns its result:
// the steps that ran, what cleanup ran and skipped, and err. A failed run
// with no error of its own failed on its fuzz findings, and says so.
func (e *Engine) endRun(ctx context.Context, p *plan.Plan, cleanupStack *CleanupStack, state *RunState, outcome Outcome, ki *knownIssueLog, steps []StepResult, err error) *RunResult {
	if err == nil && outcome == OutcomeFailed {
		err = fuzzFailureError(steps)
	}
	// Cleanup is gated on what really happened, not on what the run reports:
	// a failure covered by a knownIssue leaves resources in the same state an
	// uncovered one would, so a runOn: failure cleanup must still fire.
	cleanupResults, cleanupSkipped := e.runCleanup(ctx, p, cleanupStack, state, ki.gating(outcome), steps)
	r := &RunResult{
		Outcome:          outcome,
		Steps:            steps,
		CleanupResults:   cleanupResults,
		CleanupSkipped:   cleanupSkipped,
		Error:            err,
		InstantiatedPlan: p,
	}
	if ki != nil {
		r.KnownIssues = ki.applied
		r.KnownIssuesResolved = ki.resolved
		r.EndedEarly = ki.early
	}
	return r
}

// planStepIDs returns the IDs of p's main and verification steps, which no
// cleanup step ID may repeat.
func (e *Engine) planStepIDs(p *plan.Plan) []string {
	var ids []string
	for _, step := range p.Execution.Steps {
		ids = append(ids, step.StepID())
	}
	for _, step := range plan.VerificationSteps(p, e.graph, e.layeredDefaults) {
		ids = append(ids, step.StepID())
	}
	return ids
}

// pairedCleanupNodes returns the nodes that run from the cleanup stack for p:
// the graph-level cleanup of each step's node, and every node that cleanup's
// chain reaches. They run once per resource.
func (e *Engine) pairedCleanupNodes(p *plan.Plan) map[string]bool {
	paired := make(map[string]bool)
	for _, step := range p.Execution.Steps {
		node, ok := e.graph.Nodes[step.Node]
		for ok && node.Cleanup.Node != "" && !paired[node.Cleanup.Node] {
			paired[node.Cleanup.Node] = true
			node, ok = e.graph.Nodes[node.Cleanup.Node]
		}
	}
	return paired
}

// abortedCleanupBudget bounds the cleanup of an interrupted run.
const abortedCleanupBudget = 30 * time.Second

// abortedResult ends a run whose context was cancelled, such as by Ctrl+C:
// it runs cleanup under abortedCleanupBudget and records the outcome as
// aborted with the steps that ran.
func (e *Engine) abortedResult(ctx context.Context, p *plan.Plan, cleanupStack *CleanupStack, state *RunState, steps []StepResult) *RunResult {
	return e.endRun(ctx, p, cleanupStack, state, OutcomeAborted, nil, steps, fmt.Errorf("execution cancelled: %w", ctx.Err()))
}

// cleanupRunOnMatches reports whether a plan-level cleanup step with the given
// runOn value should run for the outcome. An empty runOn means always.
func cleanupRunOnMatches(runOn string, outcome Outcome) bool {
	switch runOn {
	case "", "always":
		return true
	case "success":
		return outcome == OutcomePassed
	case "failure":
		return outcome != OutcomePassed
	default:
		return false
	}
}

// runVerification executes the plan's verification steps after the main flow.
// Inputs the plan does not wire are matched by name to outputs of earlier
// steps (most recent first). Verification steps never register cleanup
// entries. A failed assertion or an error status marks the run as failed; the
// remaining verification steps still run when ContinueOnAssertionFailure is
// set, otherwise verification stops at the first failure.
func (e *Engine) runVerification(ctx context.Context, steps []plan.Step, state *RunState, offset, total int) ([]StepResult, Outcome, error) {
	var results []StepResult
	outcome := OutcomePassed
	var firstErr error

	for i, step := range steps {
		node, ok := e.graph.Nodes[step.Node]
		if !ok {
			return results, OutcomeError, fmt.Errorf("verification node %q not found in graph", step.Node)
		}
		fillValuesByOutputName(&step, node, state, e.outputSources(state, ""))

		idx := offset + i
		if e.Observer != nil {
			e.Observer.OnStepStart(idx, total, step)
		}
		sr := e.executeStepWithTracking(ctx, step, node, state)
		results = append(results, sr)
		if e.Observer != nil {
			e.Observer.OnStepComplete(idx, total, sr)
		}

		var failure error
		switch {
		case sr.Error != nil:
			return results, OutcomeError, fmt.Errorf("verification step %s: %w", stepRef(step), sr.Error)
		case sr.StatusCode >= 400:
			failure = fmt.Errorf("verification step %s returned %s", stepRef(step), failureStatusText(sr.Response, sr.StatusCode))
		case sr.ResponseBodyError != nil:
			failure = fmt.Errorf("verification step %s: %s", stepRef(step), sr.ResponseBodyError.Summary())
		case sr.Validation != nil && !sr.Validation.Passed:
			failure = fmt.Errorf("verification step %s failed mechanical validation", stepRef(step))
		}
		if failure == nil {
			failure = e.oasStrictError(step, &sr)
		}
		if failure == nil {
			if sr.Outputs != nil {
				state.StoreOutputs(step.StepID(), sr.Outputs)
			}
			continue
		}
		outcome = OutcomeFailed
		if firstErr == nil {
			firstErr = failure
		}
		if !e.ContinueOnAssertionFailure {
			break
		}
	}
	return results, outcome, firstErr
}

// atCheckpoint reports whether step is the --stop-after checkpoint. It is
// consulted after every step of the plan that passes, including an
// expectFailure step whose expected error came back.
func (e *Engine) atCheckpoint(step plan.Step) bool {
	return e.stopAfterStep != "" && step.StepID() == e.stopAfterStep
}

// checkpointResult returns the stopped result when step is the --stop-after
// checkpoint, or nil otherwise. A checkpoint skips cleanup and verification so
// the resources created so far stay alive for an external harness. outcome is
// the run's: a run that failed, such as on a fuzz finding, stops failed rather
// than stopped, so the failure is not lost.
func (e *Engine) checkpointResult(step plan.Step, stepResults []StepResult, p *plan.Plan, outcome Outcome) *RunResult {
	if !e.atCheckpoint(step) {
		return nil
	}
	r := &RunResult{
		Outcome:          OutcomeStopped,
		Stopped:          true,
		StoppedAt:        step.StepID(),
		Steps:            stepResults,
		InstantiatedPlan: p,
	}
	if outcome == OutcomeFailed {
		r.Outcome = OutcomeFailed
		r.Error = fmt.Errorf("stopped at %q after an earlier failure", step.StepID())
		if err := fuzzFailureError(stepResults); err != nil {
			r.Error = fmt.Errorf("%w (stopped at %q)", err, step.StepID())
		}
	}
	return r
}

// oasStrictError returns an error when strict OAS validation is enabled and
// the step's request or response violated the spec. Skipped validations and
// schema compilation warnings never fail a step, and expected-failure steps
// are exempt because their error responses are the point of the test.
func (e *Engine) oasStrictError(step plan.Step, result *StepResult) error {
	if !e.oasStrict || step.ExpectFailure != nil {
		return nil
	}
	n := stepOASErrorCount(result)
	if n == 0 {
		return nil
	}
	return fmt.Errorf("step %s: OAS validation failed in strict mode (%d error(s))", stepRef(step), n)
}

// stepOASErrorCount returns how many request and response violations a step's
// OpenAPI validation found, across every request of a repeated step.
func stepOASErrorCount(result *StepResult) int {
	if len(result.Iterations) == 0 {
		return oasErrorCount(result.OASValidation)
	}
	n := 0
	for _, it := range result.Iterations {
		n += oasErrorCount(it.OASValidation)
	}
	return n
}

// oasErrorCount returns how many request and response violations a validation
// found. A skipped validation, or none, counts zero.
func oasErrorCount(v *oas.ValidationResult) int {
	if v == nil || v.Skipped {
		return 0
	}
	n := 0
	if v.Request != nil {
		n += len(v.Request.Errors)
	}
	if v.Response != nil {
		n += len(v.Response.Errors)
	}
	return n
}

// unexpectedStatusText says what an expectFailure step got instead of the
// failure it expected, and, for an error its body reported, what made that
// the status: "400 (a body error in a 200 response)". A different failing
// status adds what the response says went wrong, as a step that fails
// without expecting to does: "403: This feature is unavailable."
func unexpectedStatusText(r *StepResult) string {
	text := r.ExpectFailure.ActualText()
	switch rbe := r.ResponseBodyError; {
	case rbe != nil && rbe.Status != 0:
		text += fmt.Sprintf(" (a body error in a %d response)", r.StatusCode)
	case rbe != nil:
		text += ", whose body reports an error that its errorDetection rule gives no status, so it can't match a failure status"
	case r.StatusCode >= 400:
		if msg := failureMessage(r.Response); msg != "" {
			text += ": " + msg
		}
	}
	return text
}

// stepRef names a step in an error message by its ID, which is what
// --stop-after, dependsOn, and the archive use, adding the node when the two
// differ so that two steps on one node can be told apart: "addSocks" (addItem).
func stepRef(step plan.Step) string {
	id := step.StepID()
	if id == step.Node {
		return strconv.Quote(id)
	}
	return fmt.Sprintf("%q (%s)", id, step.Node)
}

// stopAfterError returns an error when no step has the ID --stop-after names.
// Run output shows a node beside each step ID, so when the name is a node the
// error lists the IDs of the steps that run it. A fuzz case, or a copy of a
// setup step made for one, is not a checkpoint: what it leaves behind is the
// case's, not the plan's.
func stopAfterError(name string, steps []plan.Step) error {
	var ids []string
	for _, step := range steps {
		if step.StepID() == name {
			switch {
			case step.Fuzz != nil:
				return fmt.Errorf("--stop-after: %q is a fuzz case of step %q; stop after a step of the plan", name, step.Fuzz.Target)
			case step.FuzzSetup != "":
				return fmt.Errorf("--stop-after: %q is a copy of setup step %q made for fuzz case %q; stop after a step of the plan", name, step.VariantOf, step.FuzzSetup)
			}
			return nil
		}
		if step.Node == name {
			ids = append(ids, strconv.Quote(step.StepID()))
		}
	}
	switch len(ids) {
	case 0:
		return fmt.Errorf("--stop-after: no step %q in plan", name)
	case 1:
		return fmt.Errorf("--stop-after: no step %q in plan (node %s is step %s)", name, name, ids[0])
	default:
		return fmt.Errorf("--stop-after: no step %q in plan (node %s is steps %s)", name, name, strings.Join(ids, ", "))
	}
}

// fillValuesByOutputName wires any node input the step leaves unset to the
// first of sources, step IDs most recent first, that produced an output with
// the same name.
func fillValuesByOutputName(step *plan.Step, node *graph.Node, state *RunState, sources []string) {
	if step.Values == nil {
		step.Values = make(map[string]plan.StepValue)
	}
	for _, input := range node.Inputs {
		if _, set := step.Values[input.Name]; set {
			continue
		}
		for _, id := range sources {
			if _, err := state.GetOutput(id, input.Name); err == nil {
				step.Values[input.Name] = plan.StepValue{From: id + "." + input.Name}
				break
			}
		}
	}
}

// outputSources lists, most recent first, the steps an input matched by
// output name may read: for forStep, a fuzz case or a copy of a setup step
// made for one, that case's own steps and then the happy path's; for anything
// else, such as a verification step or a plan-level cleanup (forStep ""), the
// happy path's alone. A fuzz case's resources are never taken for the happy
// path's, nor another case's for its own.
func (e *Engine) outputSources(state *RunState, forStep string) []string {
	var owner map[string]string
	if e.fuzzRun != nil {
		owner = e.fuzzRun.owner
	}
	ownCase := owner[forStep]
	executed := state.ExecutedSteps()
	var own, main []string
	for i := len(executed) - 1; i >= 0; i-- {
		id := executed[i]
		switch o := owner[id]; {
		case o == "":
			main = append(main, id)
		case ownCase != "" && o == ownCase:
			own = append(own, id)
		}
	}
	return append(own, main...)
}

// stepInputs holds the inputs resolved for a step, so that every attempt of a
// retried step sends the same values.
type stepInputs struct {
	resolved    bool
	inputs      map[string]any
	selections  []SelectionDecision
	resolutions []ValueResolution
	now         time.Time // when they were resolved; assertion expressions read it too
}

// executeStepWith executes one attempt of a step. When prepared already holds
// the step's inputs, they are used as they are: a retry resends what the first
// attempt sent, including pool picks and dates. Otherwise the inputs are
// resolved, and a successful resolution fills prepared when it is non-nil. A
// failed resolution is not kept, so the next attempt resolves again.
func (e *Engine) executeStepWith(ctx context.Context, step plan.Step, node *graph.Node, state *RunState, prepared *stepInputs) StepResult {
	start := time.Now()
	sid := step.StepID()

	var inputs map[string]any
	var selections []SelectionDecision
	var resolutions []ValueResolution
	var resolvedAt time.Time
	if prepared != nil && prepared.resolved {
		inputs, selections, resolutions, resolvedAt = prepared.inputs, prepared.selections, prepared.resolutions, prepared.now
	} else {
		// Construct ResolveContext from engine fields
		rctx := e.buildResolveContext(node)
		if e.draws != nil {
			rctx.Rand = e.draws.next(sid)
		}
		resolvedAt = rctx.Now

		// Resolve inputs
		var err error
		inputs, selections, resolutions, err = ResolveInputsWithContext(ctx, step, node, e.graph, state, rctx)
		if err != nil {
			return StepResult{
				StepID:      sid,
				Node:        step.Node,
				Inputs:      inputs,
				Selections:  selections,
				Resolutions: resolutions,
				Error:       fmt.Errorf("resolving inputs: %w", err),
				StartTime:   start,
				Duration:    time.Since(start),
			}
		}

		// Overlay value overrides win over plan/graph-resolved values. Each
		// replaces the input's resolution record, so the archive shows what was
		// sent.
		overlayValues, _ := e.router.ResolveValueOverride(node.Name)
		for k, v := range overlayValues {
			if step.Fuzz != nil && step.Fuzz.Input == k {
				continue // the case's value is what the step is for
			}
			inputs[k] = v
			resolutions = recordOverrideValue(resolutions, k, v)
		}

		// Store resolved inputs so later steps can reference them via fromInput
		state.StoreInputs(sid, inputs)
		if prepared != nil {
			*prepared = stepInputs{resolved: true, inputs: inputs, selections: selections, resolutions: resolutions, now: resolvedAt}
		}
	}

	// Get adapter
	adp, err := e.registry.Get(node.Adapter)
	if err != nil {
		return StepResult{
			StepID:      sid,
			Node:        step.Node,
			Inputs:      inputs,
			Selections:  selections,
			Resolutions: resolutions,
			Error:       fmt.Errorf("getting adapter: %w", err),
			StartTime:   start,
			Duration:    time.Since(start),
		}
	}

	// Resolve executor/config/rewrite for this node
	exec, cfg, rewrite := e.router.Resolve(node.Name)
	actualBaseURL := exec.Target()

	// Build request, then apply a fuzz case's patch to it
	req, err := adp.BuildRequest(inputs, cfg)
	if err == nil && step.Fuzz != nil {
		for _, p := range step.Fuzz.Patch {
			if perr := adapter.ApplyPatch(req, p.Where, p.Path, p.Op, p.Value); perr != nil {
				err = fmt.Errorf("fuzz case %s: %w", step.Fuzz.ID, perr)
				break
			}
		}
	}
	if err != nil {
		return StepResult{
			StepID:        sid,
			Node:          step.Node,
			Inputs:        inputs,
			Selections:    selections,
			Resolutions:   resolutions,
			Error:         fmt.Errorf("building request: %w", err),
			StartTime:     start,
			Duration:      time.Since(start),
			ActualBaseURL: actualBaseURL,
		}
	}

	// Apply path rewriting if configured for this node. A gRPC request's path
	// is its method, which a strip-and-prefix rewrite cannot mean anything
	// for; config rejects that combination when an environment names both, and
	// the guard here holds for a route assembled any other way.
	originalPath := req.Path
	if rewrite != nil && !req.IsGRPC() {
		req.Path = adapter.RewritePath(req.Path, rewrite)
	}

	// Raw body overrides the adapter-built body after template substitution,
	// letting mutations inject malformed payloads.
	if step.RawBody != "" {
		req.Body = []byte(step.RawBody)
	}

	// Execute, after waiting for the pacer
	resp, err := e.send(ctx, exec, req)
	if err != nil {
		sr := StepResult{
			StepID:        sid,
			Node:          step.Node,
			Inputs:        inputs,
			Selections:    selections,
			Resolutions:   resolutions,
			Request:       req,
			Error:         err,
			StartTime:     start,
			Duration:      time.Since(start),
			ActualBaseURL: actualBaseURL,
		}
		if rewrite != nil {
			sr.OriginalPath = originalPath
		}
		return sr
	}

	result := StepResult{
		StepID:        sid,
		Node:          step.Node,
		Inputs:        inputs,
		Selections:    selections,
		Resolutions:   resolutions,
		Request:       req,
		Response:      resp,
		StatusCode:    resp.StatusCode,
		StartTime:     start,
		Duration:      time.Since(start),
		ActualBaseURL: actualBaseURL,
	}
	if rewrite != nil {
		result.OriginalPath = originalPath
	}

	// Extract outputs (only on success). An error the body reports is looked
	// for first: such a body rarely has the shape a success's outputs are
	// read from, and the error, not the outputs it lacks, is what the step
	// came back with. A fuzz case is judged on its response, so one whose
	// outputs can't be read, such as an error page behind a 200, carries on
	// without them rather than failing as if nothing had come back.
	if resp.StatusCode < 400 {
		result.ResponseBodyError = e.detectBodyError(node, resp.Body)
		outputs, err := adp.ExtractOutputs(resp)
		switch {
		case err != nil && result.ResponseBodyError != nil:
			// The body error is the step's failure; it has no outputs.
		case err != nil && step.Fuzz == nil:
			result.Error = fmt.Errorf("extracting outputs: %w", err)
			return result
		case err != nil:
			result.OutputsError = err.Error()
		default:
			tmpl, hasTemplate := e.registry.GetTemplate(node.Adapter)
			if hasTemplate {
				convertHeaderOutputs(outputs, node, tmpl)
			}
			outputs = echoInputOutputs(outputs, node, inputs)
			result.Outputs = outputs

			// Record transform script if present
			if hasTemplate && tmpl.HasTransform() {
				result.TransformScript = tmpl.Response.Transform
			}

			result.DisplayOutputs = displayOutputs(node, outputs)
		}
	}

	// OAS schema validation runs before mechanical assertions so that the
	// schema assertion type can surface its results.
	if e.oasCache != nil && node.OAS != nil && req != nil && resp != nil {
		result.OASValidation = oas.ValidateStep(
			node, e.graphOAS, e.oasCache,
			req.Method, req.Path, req.Headers, req.Body,
			resp.StatusCode, resp.Headers, resp.Body,
		)
	}

	e.runStepAssertions(step, node, state, &result, inputs, resolvedAt)
	if resp.StatusCode >= 400 {
		e.readRefusedResource(node, adp, &result, inputs)
	}
	return result
}

// refusedOutputsReader is an adapter that can read the resource a refused
// request created all the same: a template with a refusedResource path.
type refusedOutputsReader interface {
	RefusedOutputs(resp *adapter.Response) (map[string]any, bool, error)
}

// readRefusedResource gives a step the API refused the outputs of what the
// refusal created all the same, when its template says where the error body
// holds it, read as a success's outputs are. They are read after the step's
// assertions, which check what the refusal said. One whose outputs can't be
// read fails the step as a success's would, since its cleanup has nothing to
// name the resource by.
func (e *Engine) readRefusedResource(node *graph.Node, adp adapter.Adapter, result *StepResult, inputs map[string]any) {
	reader, ok := adp.(refusedOutputsReader)
	if !ok {
		return
	}
	outputs, created, err := reader.RefusedOutputs(result.Response)
	if !created {
		return
	}
	tmpl, _ := e.registry.GetTemplate(node.Adapter)
	if err != nil {
		result.Error = fmt.Errorf("reading the resource the refused request created, at %s: %w", tmpl.Response.RefusedResource, err)
		return
	}
	convertHeaderOutputs(outputs, node, tmpl)
	outputs = echoInputOutputs(outputs, node, inputs)
	result.Outputs = outputs
	result.RefusedResource = tmpl.Response.RefusedResource
	result.DisplayOutputs = displayOutputs(node, outputs)
	if tmpl.HasTransform() {
		result.TransformScript = tmpl.Response.Transform
	}
}

// keepRefusedResource stores the outputs of what a refused step created all
// the same and pushes its node's cleanup, as a step that succeeds does, so the
// resource is released by its own id rather than left to fail a later run. A
// step that created nothing is left as it is.
func keepRefusedResource(step plan.Step, node *graph.Node, result *StepResult, state *RunState, cleanupStack *CleanupStack) {
	if result.Error != nil || result.RefusedResource == "" {
		return
	}
	state.StoreOutputs(step.StepID(), result.Outputs)
	if node.Cleanup.Node != "" {
		cleanupStack.Push(CleanupEntry{NodeName: node.Cleanup.Node, ForNode: node.Name, ForStep: step.StepID()})
	}
}

// runStepAssertions evaluates a step's mechanical assertions against result and
// sets result.Validation. A step without assertions, or a result without a
// response, is left as it is. Assertions with Raw=true evaluate against the raw
// HTTP response body. Normal assertions evaluate against serialized extracted
// outputs when available, falling back to the raw body (e.g., on 4xx
// responses).
func (e *Engine) runStepAssertions(step plan.Step, node *graph.Node, state *RunState, result *StepResult, inputs map[string]any, resolvedAt time.Time) {
	resp := result.Response
	if resp != nil && step.Assertions != nil && len(step.Assertions.Mechanical) > 0 {
		merged := &validate.MechanicalResult{Passed: true}
		// Expressions in a fieldEquals value or a quoted predicate string read
		// the step's inputs, as step values do, earlier steps' outputs, and the
		// time the inputs were resolved, so a retry compares with the dates it
		// resent.
		ectx := e.assertionExprContext(node, state, inputs, resolvedAt)
		predicateEval := func(expr string, fields map[string]any) (bool, error) {
			return plan.EvalPredicateWithExprs(expr, fields, ectx)
		}
		var rawAssertions, normalAssertions []plan.MechanicalAssertion
		for _, a := range step.Assertions.Mechanical {
			// A status assertion that expects success (a composed "2xx" default,
			// or one written before an overlay added expectFailure) can never
			// hold on a negative step, so it is reported as skipped. One that
			// agrees with expectFailure, such as 409 or 4xx, is evaluated.
			if step.ExpectFailure != nil && a.Type == string(validate.AssertStatus) && plan.ContradictsFailure(a.Expect) {
				merged.Results = append(merged.Results, validate.AssertionResult{
					Type:    validate.AssertStatus,
					Passed:  true,
					Skipped: true,
					Message: fmt.Sprintf("status assertion expecting %v contradicts expectFailure", a.Expect),
				})
				continue
			}
			if a.Type == string(validate.AssertFieldEquals) {
				expanded, err := plan.EvalExpr(a.Value, ectx)
				if err != nil {
					merged.Results = append(merged.Results, validate.AssertionResult{
						Type:    validate.AssertFieldEquals,
						Path:    a.Path,
						Raw:     a.Raw,
						Message: fmt.Sprintf("expanding value %v: %v", a.Value, err),
					})
					merged.Passed = false
					continue
				}
				a.Value = expanded
			}
			if a.Raw {
				rawAssertions = append(rawAssertions, a)
			} else {
				normalAssertions = append(normalAssertions, a)
			}
		}

		// A refused step's outputs are those of what the refusal created; its
		// assertions check what the refusal said, in the error body.
		normalBody, normalEval := resp.Body, predicateEval
		if result.Outputs != nil && result.RefusedResource == "" {
			if ob, err := json.Marshal(result.Outputs); err == nil {
				normalBody, normalEval = ob, namingMissingOutputs(predicateEval)
			}
		} else if why := noOutputsReason(result); why != "" {
			normalEval = namingFailedStep(predicateEval, why)
		}

		schemaCheck := buildSchemaCheck(result.OASValidation)
		// A status assertion reads the status the response stands for, so one
		// that pins the failure an expectFailure step expects, such as a 400
		// out of 4xx, holds for an error the body reports as one.
		failureStatus, failureName := result.FailureStatus()
		statusInfo := validate.StatusInfo{Code: failureStatus, GRPCName: failureName}

		if len(normalAssertions) > 0 {
			nr := validate.RunMechanical(statusInfo, normalBody,
				withDisplayedExprs(convertAssertions(normalAssertions), ectx), normalEval, schemaCheck)
			merged.Results = append(merged.Results, nr.Results...)
			if !nr.Passed {
				merged.Passed = false
			}
		}
		if len(rawAssertions) > 0 {
			rr := validate.RunMechanical(statusInfo, resp.Body,
				withDisplayedExprs(convertAssertions(rawAssertions), ectx), predicateEval, schemaCheck)
			merged.Results = append(merged.Results, rr.Results...)
			if !rr.Passed {
				merged.Passed = false
			}
		}
		result.Validation = merged
	}
}

// assertionExprContext is the expression context of a step's assertions and of
// its repeat condition: its inputs, the time they were resolved, and, through
// state, the outputs of the steps that ran before it.
func (e *Engine) assertionExprContext(node *graph.Node, state *RunState, inputs map[string]any, resolvedAt time.Time) plan.ExprContext {
	rctx := e.buildResolveContext(node)
	ectx := plan.ExprContext{Now: resolvedAt, Env: rctx.EnvLookup, Values: inputs, Random: rctx.Random}
	if state != nil {
		ectx.Outputs = state.OutputValue
	}
	return ectx
}

// displayOutputs returns the outputs node tags for display, in the order the
// node declares them.
func displayOutputs(node *graph.Node, outputs map[string]any) []DisplayOutput {
	var shown []DisplayOutput
	for _, out := range node.Outputs {
		if out.Display == "" {
			continue
		}
		if v, ok := outputs[out.Name]; ok {
			shown = append(shown, DisplayOutput{Label: out.Display, Name: out.Name, Value: v})
		}
	}
	return shown
}

// namingMissingOutputs wraps the predicate evaluator of assertions that read a
// step's outputs. When a predicate names an output the step didn't produce,
// such as an optional one the response didn't hold, the error says so, since
// the predicate package's own message doesn't know its fields are outputs.
func namingMissingOutputs(eval validate.PredicateEvalFunc) validate.PredicateEvalFunc {
	return func(expr string, outputs map[string]any) (bool, error) {
		ok, err := eval(expr, outputs)
		var unknown *predicate.UnknownFieldError
		if errors.As(err, &unknown) {
			name, _, _ := strings.Cut(unknown.Name, ".")
			if _, produced := outputs[name]; !produced {
				return ok, fmt.Errorf("%w: the step produced no output %q (an optional output is absent when the response doesn't hold it)", err, name)
			}
		}
		return ok, err
	}
}

// noOutputsReason says why the assertions of a step that came back read its
// body rather than outputs, when it is because the step failed: "the step
// returned 403", or "the response body reports an error". It is "" for any
// other step.
func noOutputsReason(result *StepResult) string {
	switch {
	case result.Response == nil:
		return ""
	case result.StatusCode >= 400:
		return "the step returned " + ActualStatusText(result.Response, result.StatusCode)
	case result.ResponseBodyError != nil:
		return "the response body reports an error"
	}
	return ""
}

// namingFailedStep wraps the predicate evaluator of a step that failed, whose
// assertions read its error body rather than outputs. A predicate that names
// a field the error body doesn't hold, usually an output the step would have
// had on success, says why the field is missing, rather than reading as a
// mistake in the plan.
func namingFailedStep(eval validate.PredicateEvalFunc, why string) validate.PredicateEvalFunc {
	return func(expr string, fields map[string]any) (bool, error) {
		ok, err := eval(expr, fields)
		var unknown *predicate.UnknownFieldError
		if errors.As(err, &unknown) {
			return ok, fmt.Errorf("%w: %s, so the predicate read the error body, not outputs", err, why)
		}
		return ok, err
	}
}

// buildSchemaCheck returns a SchemaCheckFunc that reports the OAS response
// validation result as a schema assertion outcome. Returns nil when no OAS
// validation is available so checkSchema can mark the assertion Skipped.
func buildSchemaCheck(v *oas.ValidationResult) validate.SchemaCheckFunc {
	if v == nil {
		return nil
	}
	return func(a validate.MechanicalAssertion) validate.AssertionResult {
		ar := validate.AssertionResult{}
		if v.Skipped {
			ar.Passed = true
			ar.Skipped = true
			ar.Message = "schema validation skipped: " + v.SkipReason
			return ar
		}
		if v.Response == nil {
			ar.Passed = true
			ar.Skipped = true
			ar.Message = "schema validation skipped: no response body validated"
			return ar
		}
		if v.Response.Skipped {
			ar.Passed = true
			ar.Skipped = true
			ar.Message = "schema validation skipped: " + v.Response.SkipReason
			return ar
		}
		if v.Response.Valid {
			ar.Passed = true
			ar.Message = "response matches OAS schema"
			return ar
		}
		ar.Passed = false
		msgs := make([]string, 0, len(v.Response.Errors))
		for _, e := range v.Response.Errors {
			if e.Path != "" {
				msgs = append(msgs, e.Path+": "+e.Message)
			} else {
				msgs = append(msgs, e.Message)
			}
		}
		ar.Message = "response does not match OAS schema: " + strings.Join(msgs, "; ")
		return ar
	}
}

// buildResolveContext creates a ResolveContext from the engine's configuration.
// Always returns a non-nil context so that expression evaluation and constraint
// checking are active.
func (e *Engine) buildResolveContext(node *graph.Node) *ResolveContext {
	envLookup := os.Getenv
	if len(e.envValues) > 0 {
		envLookup = func(key string) string {
			if v := os.Getenv(key); v != "" {
				return v
			}
			return e.envValues[key]
		}
	}
	return &ResolveContext{
		Now:       time.Now(),
		EnvLookup: envLookup,
		KB:        e.KB,
		Node:      node,
		Plan:      e.plan,
		Registry:  e.registry,

		LayeredDefaults: e.layeredDefaults,
	}
}

// convertAssertions bridges plan.MechanicalAssertion to validate.MechanicalAssertion.
// withDisplayedExprs fills in the text a predicate's message shows: the
// predicate with the {{…}} expressions in its literals expanded, so the message,
// and the archive, say what was compared.
func withDisplayedExprs(assertions []validate.MechanicalAssertion, ectx plan.ExprContext) []validate.MechanicalAssertion {
	for i, a := range assertions {
		if a.Type != validate.AssertPredicate || !plan.ContainsExpr(a.Expr) {
			continue
		}
		if text, err := plan.ExpandPredicateText(a.Expr, ectx); err == nil {
			assertions[i].Display = text
		}
	}
	return assertions
}

func convertAssertions(planAssertions []plan.MechanicalAssertion) []validate.MechanicalAssertion {
	result := make([]validate.MechanicalAssertion, len(planAssertions))
	for i, pa := range planAssertions {
		result[i] = validate.MechanicalAssertion{
			Type:   validate.AssertionType(pa.Type),
			Expect: pa.Expect,
			Ref:    pa.Ref,
			Path:   pa.Path,
			Value:  pa.Value,
			Expr:   pa.Expr,
			Raw:    pa.Raw,
		}
	}
	return result
}
