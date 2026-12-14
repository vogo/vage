/*
 * Licensed to the Apache Software Foundation (ASF) under one or more
 * contributor license agreements.  See the NOTICE file distributed with
 * this work for additional information regarding copyright ownership.
 * The ASF licenses this file to You under the Apache License, Version 2.0
 * (the "License"); you may not use this file except in compliance with
 * the License.  You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package taskagent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/vogo/largemodel/schema"
	"github.com/vogo/vage/interrupt"
)

// Sentinel errors for the interrupt/resume path. Match with errors.Is.
var (
	// ErrInterruptConfig reports a broken interrupt configuration: exactly
	// one of store / policy is set, or both a custom policy and tool names
	// are configured at once. NewValidated / QuickValidated return it at
	// construction time; the runtime entry points keep it as a last line of
	// defense. Both-or-neither and exactly-one-source is required — see the
	// InterruptConfig docs. The error is returned wrapped with context, so
	// match it with errors.Is rather than ==.
	ErrInterruptConfig = errors.New("vage: WithInterruptStore and WithInterruptPolicy must both be configured, or neither")

	// ErrInterruptAgentMismatch is returned by ResumeInterrupt when the
	// persisted record's AgentID does not match this Agent's ID.
	ErrInterruptAgentMismatch = errors.New("vage: interrupt record belongs to a different agent")

	// ErrIncompatibleInterruptTools is returned by ResumeInterrupt when a
	// tool call that will run a handler names a tool this Agent's registry
	// does not recognize. Injected pending calls need no handler; approved
	// Execute pending calls are checked together with ordinary siblings.
	ErrIncompatibleInterruptTools = errors.New("vage: interrupt record references tools this agent cannot execute")

	// ErrInterruptPolicyDrift is returned when a frozen record carries a
	// policy fingerprint the current policy cannot confirm, and no
	// successor interrupt is created. Handlers do not run and the record
	// is left Ready. maybeInterrupt also returns it, wrapped, when
	// InterruptWitness and Intercept disagree — that path does not Create.
	ErrInterruptPolicyDrift = errors.New("vage: interrupt policy fingerprint does not match the frozen record")
)

// checkInterruptConfig enforces the interrupt invariants on the final
// option state: store and policy are either both configured or neither, and
// a policy comes from exactly one source (custom policy or tool names). It
// is the single validation shared by NewValidated / QuickValidated at
// construction time and by preflightEntry on every run-class entry as the
// runtime defense.
func (a *Agent) checkInterruptConfig() error {
	switch {
	case a.interruptStore == nil && a.interruptPolicy == nil:
		return nil
	case isInterruptBothSources(a.interruptPolicy):
		// Reported before the store-missing case so the caller sees the most
		// specific defect first: a both-sources marker with a nil store is
		// doubly broken, and the policy-source conflict is the actionable one.
		return fmt.Errorf("%w: both InterruptPolicy and ToolNames are set; choose one policy source", ErrInterruptConfig)
	case a.interruptStore == nil:
		return fmt.Errorf("%w: InterruptPolicy configured without InterruptStore", ErrInterruptConfig)
	case a.interruptPolicy == nil:
		return fmt.Errorf("%w: InterruptStore configured without InterruptPolicy", ErrInterruptConfig)
	default:
		return nil
	}
}

// isInterruptBothSources reports whether p is the marker installed when a
// single InterruptConfig sets both Policy and ToolNames. Validation rejects
// it instead of silently preferring one source; a later option that
// replaces interruptPolicy clears the conflict.
func isInterruptBothSources(p InterruptPolicy) bool {
	_, ok := p.(interruptBothSources)
	return ok
}

// interruptBothSources is the marker policy installed by WithInterrupt when
// its InterruptConfig sets both Policy and ToolNames — a combination the
// framework refuses to disambiguate. Intercept never runs on it: both the
// validated constructors and the runtime preflight reject the agent first.
type interruptBothSources struct{}

func (interruptBothSources) Intercept(context.Context, string, []schema.ToolCall) []string {
	panic("vage: interruptBothSources must never reach Intercept; configuration validation should have rejected it")
}

// InterruptConfig aggregates the four settings that jointly enable the
// interrupt choke point — the persistence store, the policy that decides
// which tool calls in a batch need an external decision, the tool-name
// shortcut that derives such a policy, and the resume lease TTL. Prefer
// WithInterrupt over the four single-field options so the group reads as
// one reviewable unit and NewValidated / QuickValidated surface a bad
// combination at construction time.
//
// Store and Policy (or ToolNames) are the enable pair: both set enables the
// interrupt, neither disables it, and exactly one is a configuration error.
// Policy and ToolNames are two ways to say the same thing — do not set both;
// the framework refuses to pick one silently. ToolNames derives a
// name-matching policy; a non-nil empty list is a legal explicit empty
// policy that never interrupts (nil ToolNames means "no policy source" and
// is an error when Store is set). LeaseTTL <= 0 keeps the current default
// lease. Because the grouped option replaces the whole group, a lease-only
// InterruptConfig resets Store and Policy to nil — the "lease override alone
// neither enables nor disables" guarantee holds only for the flat
// WithInterruptLeaseTTL.
type InterruptConfig struct {
	Store     interrupt.Store
	Policy    InterruptPolicy
	ToolNames []string
	LeaseTTL  time.Duration
}

// WithInterrupt assigns the interrupt configuration as one unit, replacing
// every field of the group at its position in the option list. Later
// single-field interrupt options still override — or break — what it set,
// following the package's "later-applied-wins" rule; validation always
// runs on the final state.
//
// ToolNames is the name-matching shortcut for Policy. Setting both is an
// error reported as ErrInterruptConfig by NewValidated / QuickValidated.
// A nil ToolNames is "no policy source" (an error when Store is set); pass
// an explicit empty slice for a never-firing policy, matching the flat
// WithInterruptToolNames() with zero names.
//
// LeaseTTL <= 0 keeps the current lease default. Because the whole group is
// replaced, a lease-only InterruptConfig also resets Store and Policy to
// nil — write the full group, or use the flat WithInterruptLeaseTTL for a
// lease that leaves the enable pair untouched.
func WithInterrupt(c InterruptConfig) Option {
	return func(a *Agent) {
		a.interruptStore = c.Store
		switch {
		case c.ToolNames != nil && c.Policy != nil:
			a.interruptPolicy = interruptBothSources{}
		case c.ToolNames != nil:
			a.interruptPolicy = interruptPolicyByToolName(toolNameSet(c.ToolNames))
		case c.Policy != nil:
			a.interruptPolicy = c.Policy
		default:
			a.interruptPolicy = nil
		}
		if c.LeaseTTL > 0 {
			a.interruptLeaseTTL = c.LeaseTTL
		} else {
			a.interruptLeaseTTL = defaultInterruptLeaseTTL
		}
	}
}

// toolNameSet builds the name→empty map behind the tool-name policy,
// skipping empty names.
func toolNameSet(names []string) map[string]struct{} {
	set := make(map[string]struct{}, len(names))
	for _, n := range names {
		if n == "" {
			continue
		}
		set[n] = struct{}{}
	}
	return set
}

// maybeInterrupt asks the configured InterruptPolicy about the current tool
// batch and, if it flags at least one call, durably persists an interrupt
// record before reporting the batch must suspend. continuation is the
// message list up to and including the assistant tool-call message that
// produced calls (already appended by runReactLoop). A non-nil error here
// is a hard Run error: an unpersisted suspend has no resumable meaning, so
// runReactLoop must not fabricate StopReasonInterrupted around it.
func (a *Agent) maybeInterrupt(
	ctx context.Context,
	rc *runContext,
	p runParams,
	continuation []schema.Message,
	calls []schema.ToolCall,
) (*schema.InterruptDescriptor, bool, error) {
	pending := a.interruptPolicy.Intercept(ctx, rc.sessionID, calls)
	var snap interrupt.PolicySnapshot
	if w, ok := a.interruptPolicy.(InterruptWitness); ok {
		snap = w.Witness(ctx, rc.sessionID, calls)
		if err := consistentAssessments(calls, pending, snap); err != nil {
			return nil, false, fmt.Errorf("%w: %s", ErrInterruptPolicyDrift, err.Error())
		}
	}
	if len(pending) == 0 {
		return nil, false, nil
	}

	if err := validateBatchAddressable(calls); err != nil {
		return nil, false, fmt.Errorf("vage: interrupt: %w", err)
	}
	if err := validatePendingSubset(calls, pending); err != nil {
		return nil, false, fmt.Errorf("vage: interrupt: %w", err)
	}

	rec := &interrupt.Record{
		SessionID: rc.sessionID,
		AgentID:   a.ID(),
		Protocol:  a.Protocol(),
		ToolCalls: calls,
		Pending:   pending,
		Messages:  continuation,
		// This Run's finalize (guaranteed to run synchronously before Run
		// returns to its own caller, on this same suspend path) promotes
		// rc.reqMsgs starting at rc.br.sessionMsgCount and withholds the
		// response messages — see finalizeRun/interruptSafeRespMsgs.
		// Reserving len(rc.reqMsgs) here so Resume's own eventual write
		// starts right after them, instead of colliding on the same keys.
		SessionMsgCount: rc.br.sessionMsgCount + len(rc.reqMsgs),
		Params:          runParamsToEffective(p),
		Iteration:       rc.iteration,
		Usage:           rc.totalUsage,
		Estimated:       rc.estimated,
		TokensConsumed:  rc.tracker.Consumed(),
		Policy:          snap,
	}

	if err := a.interruptStore.Create(ctx, rec); err != nil {
		return nil, false, fmt.Errorf("vage: persist interrupt: %w", err)
	}

	return interruptDescriptorFromRecord(rec), true, nil
}

func interruptCreatedEvent(agentID, sessionID string, iteration int, desc *schema.InterruptDescriptor) schema.Event {
	var pending []string
	var interruptID string
	if desc != nil {
		interruptID = desc.InterruptID
		pending = make([]string, 0, len(desc.Pending))
		for _, tc := range desc.Pending {
			pending = append(pending, tc.ID)
		}
	}
	return schema.NewEvent(schema.EventInterruptCreated, agentID, sessionID, schema.InterruptCreatedData{
		InterruptID:        interruptID,
		Iteration:          iteration,
		PendingToolCallIDs: pending,
	})
}

// validateBatchAddressable enforces the framework's addressing contract for
// a batch that is about to suspend: every ToolCall.ID must be non-empty and
// unique. The framework never synthesizes or rewrites a vendor call ID, so
// a batch that violates this cannot be persisted in a resumable way.
func validateBatchAddressable(calls []schema.ToolCall) error {
	seen := make(map[string]struct{}, len(calls))
	for _, tc := range calls {
		if tc.ID == "" {
			return fmt.Errorf("tool call %q has an empty id", tc.Name)
		}
		if _, dup := seen[tc.ID]; dup {
			return fmt.Errorf("duplicate tool call id %q", tc.ID)
		}
		seen[tc.ID] = struct{}{}
	}
	return nil
}

// validatePendingSubset enforces that Pending is a unique subset of the
// batch's ToolCall IDs. Empty is not a valid flagged set — Intercept
// already treated that as "do not interrupt". Duplicates would make
// resume allocate a negative sibling slice and panic.
func validatePendingSubset(calls []schema.ToolCall, pending []string) error {
	known := make(map[string]struct{}, len(calls))
	for _, tc := range calls {
		known[tc.ID] = struct{}{}
	}
	seen := make(map[string]struct{}, len(pending))
	for _, id := range pending {
		if id == "" {
			return fmt.Errorf("%w: pending id is empty", interrupt.ErrInvalidArgument)
		}
		if _, ok := known[id]; !ok {
			return fmt.Errorf("%w: pending id %q is not among tool calls", interrupt.ErrInvalidArgument, id)
		}
		if _, dup := seen[id]; dup {
			return fmt.Errorf("%w: duplicate pending id %q", interrupt.ErrInvalidArgument, id)
		}
		seen[id] = struct{}{}
	}
	return nil
}

// interruptDescriptorFromRecord projects the wire-level summary from a
// full Record, preserving the original ToolCalls order. Pending here means
// "still awaiting a decision" — rec.Pending is the batch's fixed original
// set, so an ID that already has a committed rec.Decisions entry is
// excluded even though it stays in rec.Pending for the record's own
// lifetime bookkeeping.
func interruptDescriptorFromRecord(rec *interrupt.Record) *schema.InterruptDescriptor {
	stillPending := make(map[string]struct{}, len(rec.Pending))
	for _, id := range rec.Pending {
		if _, decided := rec.Decisions[id]; !decided {
			stillPending[id] = struct{}{}
		}
	}

	pending := make([]schema.ToolCall, 0, len(stillPending))
	for _, tc := range rec.ToolCalls {
		if _, ok := stillPending[tc.ID]; ok {
			pending = append(pending, tc)
		}
	}

	return &schema.InterruptDescriptor{InterruptID: rec.ID, Pending: pending}
}

// runParamsToEffective snapshots a resolved runParams for persistence.
func runParamsToEffective(p runParams) interrupt.EffectiveParams {
	return interrupt.EffectiveParams{
		Model:          p.model,
		Temperature:    p.temperature,
		MaxIterations:  p.maxIter,
		RunTokenBudget: p.runTokenBudget,
		MaxTokens:      p.maxTokens,
		ToolMode:       p.toolMode,
		ToolFilter:     slices.Clone(p.toolFilter),
		StopSequences:  p.stopSeq,
	}
}

// effectiveParamsToRunParams reconstructs runParams from a persisted
// snapshot. Resume uses these instead of a.resolveRunParams(nil) so a
// config change on the resuming process cannot silently change the
// remaining budget, tool scope, model or stop sequences mid-run.
func effectiveParamsToRunParams(ep interrupt.EffectiveParams) runParams {
	filter := ep.ToolFilter
	if filter == nil {
		filter = []string{}
	}
	return runParams{
		model:          ep.Model,
		temperature:    ep.Temperature,
		maxIter:        ep.MaxIterations,
		runTokenBudget: ep.RunTokenBudget,
		maxTokens:      ep.MaxTokens,
		toolMode:       ep.ToolMode,
		toolFilter:     filter,
		stopSeq:        ep.StopSequences,
		toolsFrozen:    true,
	}
}

// consistentAssessments checks that snap covers calls exactly once and that
// the flagged ids equal pending. Empty pending is valid when nothing is
// flagged. The helper does not Create.
func consistentAssessments(calls []schema.ToolCall, pending []string, snap interrupt.PolicySnapshot) error {
	if err := validatePendingSubset(calls, pending); err != nil {
		return err
	}
	flaggedByID := make(map[string]bool, len(snap.Calls))
	for _, c := range snap.Calls {
		if c.ToolCallID == "" {
			return fmt.Errorf("%w: assessment id is empty", interrupt.ErrInvalidArgument)
		}
		if _, dup := flaggedByID[c.ToolCallID]; dup {
			return fmt.Errorf("%w: duplicate assessment %q", interrupt.ErrInvalidArgument, c.ToolCallID)
		}
		flaggedByID[c.ToolCallID] = c.Flagged
	}
	if len(flaggedByID) != len(calls) {
		return fmt.Errorf("%w: assessments do not cover the tool batch", interrupt.ErrInvalidArgument)
	}
	pendingSet := make(map[string]struct{}, len(pending))
	for _, id := range pending {
		pendingSet[id] = struct{}{}
	}
	flagged := 0
	for _, tc := range calls {
		isFlagged, ok := flaggedByID[tc.ID]
		if !ok {
			return fmt.Errorf("%w: missing assessment for %q", interrupt.ErrInvalidArgument, tc.ID)
		}
		if isFlagged {
			flagged++
		}
		_, want := pendingSet[tc.ID]
		if isFlagged != want {
			return fmt.Errorf("%w: witness flagged set does not match intercept", interrupt.ErrInvalidArgument)
		}
	}
	if flagged != len(pendingSet) {
		return fmt.Errorf("%w: witness flagged set does not match intercept", interrupt.ErrInvalidArgument)
	}
	return nil
}

// classifyFrozenPolicy decides whether a Ready or Resuming record with no
// successor may execute. An empty fingerprint skips the check. A mismatch
// that still flags at least one frozen call returns execute=false so the
// caller can create a successor. Failures return ErrInterruptPolicyDrift
// and must not take a lease.
func (a *Agent) classifyFrozenPolicy(ctx context.Context, rec *interrupt.Record) (execute bool, pending []string, snap interrupt.PolicySnapshot, err error) {
	if rec.Policy.Fingerprint == "" {
		return true, nil, interrupt.PolicySnapshot{}, nil
	}
	w, ok := a.interruptPolicy.(InterruptWitness)
	if !ok {
		return false, nil, interrupt.PolicySnapshot{}, ErrInterruptPolicyDrift
	}
	snap = w.Witness(ctx, rec.SessionID, rec.ToolCalls)
	pending = a.interruptPolicy.Intercept(ctx, rec.SessionID, rec.ToolCalls)
	if err := consistentAssessments(rec.ToolCalls, pending, snap); err != nil {
		return false, nil, interrupt.PolicySnapshot{}, fmt.Errorf("%w: %s", ErrInterruptPolicyDrift, err.Error())
	}
	if snap.Fingerprint == rec.Policy.Fingerprint {
		return true, nil, interrupt.PolicySnapshot{}, nil
	}
	if len(pending) == 0 {
		return false, nil, interrupt.PolicySnapshot{}, ErrInterruptPolicyDrift
	}
	return false, slices.Clone(pending), cloneSnapshot(snap), nil
}

func cloneSnapshot(snap interrupt.PolicySnapshot) interrupt.PolicySnapshot {
	out := snap
	if len(snap.Calls) == 0 {
		out.Calls = nil
		return out
	}
	out.Calls = make([]interrupt.CallAssessment, len(snap.Calls))
	copy(out.Calls, snap.Calls)
	return out
}
