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
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/vogo/largemodel/schema"
	"github.com/vogo/vage/interrupt"
)

// generateLeaseOwner returns an opaque token identifying this
// ResumeInterrupt call as a lease holder. It need not be globally unique
// forever — only unlikely enough to collide within one lease TTL window —
// so a 12-byte random hex token is more than sufficient.
func generateLeaseOwner() string {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "owner-" + hex.EncodeToString([]byte(time.Now().Format("150405.000000")))
	}
	return hex.EncodeToString(buf[:])
}

// ResumeInterrupt addresses a persisted interrupt record by its exact ID,
// submits zero or more external decisions, and — once every pending tool
// call in the batch has a decision — resumes the ReAct loop from exactly
// that tool batch. It is the cross-process counterpart to a suspend
// produced by the InterruptPolicy choke point in runReactLoop.
//
// Omitting Decisions submits nothing and resumes on whatever is already
// committed. While any flagged call is still undecided that degenerates into
// a pure status probe — the still-pending set comes back and no tool or model
// call starts — and once every one is decided it retries the resume, which is
// how an attempt that failed after the human already paid for the decisions
// is picked up again, possibly by a process that never held them.
//
// Errors:
//   - ErrInterruptConfig when WithInterruptStore/WithInterruptPolicy are
//     not both configured.
//   - interrupt.ErrInvalidArgument for an empty InterruptID.
//   - interrupt.ErrNotFound / ErrUnknownVersion from the store.
//   - ErrInterruptAgentMismatch / schema.ErrProtocolMismatch when the
//     record does not belong to this Agent or protocol.
//   - interrupt.ErrUnknownToolCall / ErrDecisionConflict /
//     ErrAlreadyCompleted from SubmitDecisions.
//   - interrupt.ErrLeaseHeld when another resumer already holds a live
//     lease.
//   - ErrInterruptPolicyDrift when a frozen fingerprint cannot be
//     confirmed and no successor interrupt is created. Handlers do not run.
//   - ErrIncompatibleInterruptTools when a sibling call in the batch names
//     a tool this Agent's registry does not have.
//
// ResumeInterrupt does not run the agent middleware chain (WithMiddleware):
// like Resume(ctx, sessionID), it continues a run that already passed
// through it once. Run values start empty; input guards do not re-run
// (the original Run already vetted the input); external decisions and any
// freshly-executed sibling tool results still pass through tool-result
// guards; the final response still passes through output guards, message
// persistence and the terminal event path.
func (a *Agent) ResumeInterrupt(ctx context.Context, req schema.ResumeInterruptRequest) (*schema.RunResponse, error) {
	return a.ResumeWithDecisions(ctx, req.InterruptID, toStoreDecisions(req.Decisions)...)
}

// ResumeWithDecisions accepts persisted decision semantics, including
// explicit Execute approvals. Omitting decisions probes or retries the
// record just like ResumeInterrupt. The store supplies decision timestamps.
func (a *Agent) ResumeWithDecisions(ctx context.Context, id string, decisions ...interrupt.Decision) (*schema.RunResponse, error) {
	policy := policyResume

	ctx = bindRunScope(ctx, policy)
	ctx = schema.WithEventDispatcher(ctx, a.hookManager.Dispatch)

	if _, err := a.preflightEntry(ctx, policy, nil); err != nil {
		return nil, err
	}

	if a.interruptStore == nil {
		return nil, fmt.Errorf("%w: interrupt support is disabled", ErrInterruptConfig)
	}
	if id == "" {
		return nil, fmt.Errorf("%w: interrupt id is empty", interrupt.ErrInvalidArgument)
	}

	rec, err := a.interruptStore.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if rec.AgentID != a.ID() {
		return nil, fmt.Errorf("%w: record agent %q, this agent %q", ErrInterruptAgentMismatch, rec.AgentID, a.ID())
	}
	if rec.Protocol != a.Protocol() {
		return nil, fmt.Errorf("%w: record protocol %q, this agent %q", schema.ErrProtocolMismatch, rec.Protocol, a.Protocol())
	}

	if len(decisions) > 0 {
		// committed is the store's own account, taken inside its critical
		// section, of what this call wrote — the only view that stays
		// correct when a second resumer submits the same decisions
		// concurrently. Diffing a pre-submit read against the result
		// would let both racers claim the same write and emit the event
		// twice.
		updated, committed, submitErr := a.interruptStore.SubmitDecisions(ctx, rec.ID, decisions)
		if updated != nil {
			rec = updated
			a.emitInterruptDecisionEvents(ctx, rec, committed)
		}
		if submitErr != nil {
			return nil, submitErr
		}
	}

	// Still undecided: probe only. Do not look for a successor and do not
	// take a lease. A fingerprint mismatch is applied on the resume that
	// first observes Ready, which discards decisions committed before that.
	if rec.Status == interrupt.StatusPending {
		return &schema.RunResponse{
			SessionID:  rec.SessionID,
			StopReason: schema.StopReasonInterrupted,
			Interrupt:  interruptDescriptorFromRecord(rec),
		}, nil
	}

	// Successor lookup is before every execute path, including a fingerprint
	// that once again matches the old record. A successor means the old
	// decisions are abandoned even if the rules change back.
	succ, succErr := interrupt.FindSuccessor(ctx, a.interruptStore, rec.SessionID, rec.ID)
	if succErr != nil {
		return nil, succErr
	}
	if succ != nil {
		return a.finishSuperseded(ctx, rec, succ, "")
	}

	if rec.Status == interrupt.StatusCompleted {
		return nil, interrupt.ErrAlreadyCompleted
	}

	execute, pendingIDs, snap, driftErr := a.classifyFrozenPolicy(ctx, rec)
	if driftErr != nil {
		return nil, driftErr
	}

	// A fresh generated-per-call token: ResumeInterrupt does not offer a
	// caller-supplied owner identity, because the lease exists to protect
	// against a crashed *attempt*, not to let a caller impersonate one.
	owner := generateLeaseOwner()

	leased, err := a.interruptStore.AcquireLease(ctx, rec.ID, owner, a.interruptLeaseTTL)
	if err != nil {
		if errors.Is(err, interrupt.ErrNotReady) {
			// Still missing decisions: report the current pending set
			// without starting any tool or model call.
			return &schema.RunResponse{
				SessionID:  rec.SessionID,
				StopReason: schema.StopReasonInterrupted,
				Interrupt:  interruptDescriptorFromRecord(rec),
			}, nil
		}
		return nil, err
	}
	rec = leased

	// A competing resumer may have committed a successor and crashed
	// before completing the predecessor while we waited for its lease.
	succ, err = interrupt.FindSuccessor(ctx, a.interruptStore, rec.SessionID, rec.ID)
	if err != nil {
		_ = a.interruptStore.ReleaseLease(ctx, rec.ID, owner)
		return nil, err
	}
	if succ != nil {
		return a.finishSuperseded(ctx, rec, succ, owner)
	}
	// A slow store lookup can outlast the entire lease. Do not start
	// another batch under a claim a different worker can already own.
	if !rec.LeaseExpiresAt.After(time.Now()) {
		return nil, interrupt.ErrLeaseNotOwned
	}
	if !execute {
		return a.supersedeInterrupt(ctx, rec, owner, pendingIDs, snap)
	}

	plan, err := a.planInterruptBatch(rec)
	if err != nil {
		_ = a.interruptStore.ReleaseLease(ctx, rec.ID, owner)
		return nil, err
	}

	return a.resumeFromInterrupt(ctx, rec, owner, plan)
}

// emitInterruptDecisionEvents fires interrupt_decision_stored once per
// decision the store reports this submit durably committed, in the order
// the store committed them. Idempotent resubmissions and every entry after
// a rejected one are absent from committed, so the event count equals the
// number of decisions actually written — whether the batch was fully
// accepted, partially accepted, or entirely a replay.
func (a *Agent) emitInterruptDecisionEvents(ctx context.Context, rec *interrupt.Record, committed []string) {
	ready := rec.Status != interrupt.StatusPending
	for _, toolCallID := range committed {
		a.dispatch(ctx, schema.NewEvent(schema.EventInterruptDecisionStored, a.ID(), rec.SessionID, schema.InterruptDecisionStoredData{
			InterruptID: rec.ID,
			ToolCallID:  toolCallID,
			Ready:       ready,
		}))
	}
}

// toStoreDecisions converts the wire-level decisions to the persistence
// model. DecidedAt is deliberately left zero — the Store stamps it.
func toStoreDecisions(in []schema.InterruptDecision) []interrupt.Decision {
	out := make([]interrupt.Decision, len(in))
	for i, d := range in {
		out[i] = interrupt.Decision{ToolCallID: d.ToolCallID, Content: d.Content, IsError: d.IsError}
	}
	return out
}
