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
	"fmt"
	"log/slog"
	"time"

	"github.com/vogo/largemodel/schema"
	"github.com/vogo/vage/interrupt"
)

// resumeFromInterrupt re-enters the ReAct loop at the suspended tool batch
// once the lease is held and tool compatibility is confirmed: it applies
// the committed decisions and executes the batch's ordinary sibling calls
// (both pass through the same tool-result guards), then either
// short-circuits via ReturnDirect or continues runReactLoop from
// rec.Iteration+1 — the same choke points a live Run would have hit.
//
// The old record is marked Completed once this call reaches a real
// terminal path or durably creates a follow-up interrupt (both are the
// only ways runReactLoop returns without an error); on any error the lease
// is released instead, leaving the record — and the decisions already
// paid for — resumable without re-asking the human.
func (a *Agent) resumeFromInterrupt(ctx context.Context, rec *interrupt.Record, owner string, plan interruptBatch) (*schema.RunResponse, error) {
	agentID := a.ID()
	p := effectiveParamsToRunParams(rec.Params)

	// The resumed half continues the suspended Run's budget rather than
	// restarting it: same budget, same already-charged total.

	rc := &runContext{
		sessionID:  rec.SessionID,
		start:      time.Now(),
		tracker:    newBudgetTrackerAt(p.runTokenBudget, rec.TokensConsumed),
		totalUsage: rec.Usage,
		estimated:  rec.Estimated,
		br: buildResult{
			messages:        rec.Messages,
			sessionMsgCount: rec.SessionMsgCount,
		},
		// reqMsgs left nil: nothing new to promote as "request" — the
		// original user turn was already handled by the interrupted Run's
		// own (skipped) finalize; see finalizeRun's interrupted branch.
		reqMsgs:   nil,
		iteration: rec.Iteration,
	}

	a.dispatch(ctx, schema.NewEvent(schema.EventAgentStart, agentID, rc.sessionID, schema.AgentStartData{}))
	a.dispatch(ctx, schema.NewEvent(schema.EventInterruptResumed, agentID, rc.sessionID, schema.InterruptResumedData{
		InterruptID: rec.ID,
		SessionID:   rec.SessionID,
	}))

	toolMsgs, results, err := a.reconcileInterruptBatch(ctx, rc, agentID, rec, plan)
	if err != nil {
		_ = a.interruptStore.ReleaseLease(ctx, rec.ID, owner)
		return nil, err
	}

	messages := make([]schema.Message, 0, len(rec.Messages)+len(toolMsgs))
	messages = append(messages, rec.Messages...)
	messages = append(messages, toolMsgs...)

	if result, ok := a.returnDirectResult(rec.ToolCalls, results); ok {
		directMsg := schema.NewTextMessage(a.Protocol(), schema.RoleAssistant, result.Text())
		rc.lastMsg = directMsg
		rc.reactRan = true
		rc.stopReason = schema.StopReasonComplete

		resp := a.finalizeRun(ctx, rc, a.draftResponse(rc))
		a.completeInterruptRecord(ctx, rec.ID, owner)
		return resp, nil
	}

	aiTools := a.toolsForRun(p, rc.sessionID)
	mode := &syncMode{a: a, ctx: ctx}

	stopReason, err := a.runReactLoop(ctx, rc, p, messages, aiTools, mode, rec.Iteration+1)
	if err != nil {
		_ = a.interruptStore.ReleaseLease(ctx, rec.ID, owner)
		return nil, err
	}

	rc.reactRan = true
	rc.stopReason = stopReason

	resp := a.finalizeRun(ctx, rc, a.draftResponse(rc))
	a.completeInterruptRecord(ctx, rec.ID, owner)
	return resp, nil
}

// completeInterruptRecord marks rec Completed and logs (but does not fail
// the already-delivered response on) a store error — the caller already
// has their answer; a failed Complete only risks the record sitting in
// Resuming until its lease expires and becomes reclaimable again.
func (a *Agent) completeInterruptRecord(ctx context.Context, id, owner string) {
	if err := a.interruptStore.Complete(ctx, id, owner); err != nil {
		slog.Warn("vage: complete interrupt record", "error", err, "interrupt_id", id)
	}
}

// interruptBatch is the single execution plan for validation and dispatch.
// Injected results need no handler, and only approved executions receive
// an approval marker. Ordinary siblings still use normal permissions.
type interruptBatch struct {
	execute  []schema.ToolCall
	approved []string
	inject   map[string]interrupt.Decision
}

func (a *Agent) planInterruptBatch(rec *interrupt.Record) (interruptBatch, error) {
	plan := interruptBatch{inject: make(map[string]interrupt.Decision, len(rec.Pending))}
	for _, id := range rec.Pending {
		d, ok := rec.Decisions[id]
		if !ok {
			return interruptBatch{}, interrupt.ErrNotReady
		}
		if d.Execute && !d.IsError {
			plan.approved = append(plan.approved, id)
		} else {
			plan.inject[id] = d
		}
	}
	for _, tc := range rec.ToolCalls {
		if _, ok := plan.inject[tc.ID]; ok {
			continue
		}
		if a.toolRegistry == nil {
			return interruptBatch{}, fmt.Errorf("%w: no tool registry configured", ErrIncompatibleInterruptTools)
		}
		if _, ok := a.toolRegistry.Get(tc.Name); !ok {
			return interruptBatch{}, fmt.Errorf("%w: tool %q not registered", ErrIncompatibleInterruptTools, tc.Name)
		}
		plan.execute = append(plan.execute, tc)
	}
	return plan, nil
}

// Reassemble executed and injected results in the original assistant order.
func (a *Agent) reconcileInterruptBatch(ctx context.Context, rc *runContext, agentID string, rec *interrupt.Record, plan interruptBatch) ([]schema.Message, []schema.ToolResult, error) {
	sink := func(ev schema.Event) error {
		a.dispatch(ctx, ev)
		return nil
	}

	execCtx := interrupt.WithApprovedCalls(ctx, plan.approved)
	execMsgs, execResults, err := a.executeToolBatch(execCtx, rc, agentID, plan.execute, false, sink)
	if err != nil {
		return nil, nil, err
	}

	msgs := make([]schema.Message, len(rec.ToolCalls))
	results := make([]schema.ToolResult, len(rec.ToolCalls))
	next := 0
	for i, tc := range rec.ToolCalls {
		dec, injected := plan.inject[tc.ID]
		if !injected {
			msgs[i], results[i] = execMsgs[next], execResults[next]
			next++
			continue
		}
		res := schema.TextResult(tc.ID, dec.Content)
		if dec.IsError {
			res = schema.ErrorResult(tc.ID, dec.Content)
		}
		guarded, evt := a.runToolResultGuards(ctx, rc, tc, res)
		if evt != nil {
			a.dispatch(ctx, *evt)
		}
		results[i] = guarded
		msgs[i] = schema.NewToolResultMessage(a.Protocol(), guarded.ToolCallID, guarded.Text(), guarded.IsError)
	}
	return msgs, results, nil
}
