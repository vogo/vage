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
	"log/slog"
	"time"

	"github.com/vogo/largemodel/schema"
	"github.com/vogo/vage/checkpoint"
)

// ErrEmptyLLMResponse is returned by Resume when the chat completion
// returns no choices. Mirrors the corresponding error path in Run
// (which returns a plain string error) but is exported so callers can
// distinguish it from generic transport failures.
var ErrEmptyLLMResponse = errors.New("vage: empty response from LLM")

// ErrNilMiddlewareResponse reports that an agent middleware returned
// (nil, nil). The terminal path has no messages to guard, store or announce
// in that case, so the framework fails the run rather than inventing an
// empty success.
var ErrNilMiddlewareResponse = errors.New("vage: agent middleware returned a nil response without an error")

// saveIterationCheckpoint persists a snapshot of the ReAct loop state at
// the end of an iteration. final == false snapshots are written after a
// tool batch completes; final == true snapshots accompany every Run
// terminator (Complete / BudgetExhausted / MaxIterations).
//
// The function is a no-op when no IterationStore is configured. Save
// failures are logged as warnings and dropped — checkpointing is best
// effort and must never break the live ReAct loop. On success, the
// helper emits an EventCheckpointWritten hook event so trace consumers
// can correlate the iteration with the persisted snapshot.
func (a *Agent) saveIterationCheckpoint(
	ctx context.Context,
	rc *runContext,
	messages []schema.Message,
	final bool,
	stopReason schema.StopReason,
) {
	if a.iterationStore == nil {
		return
	}

	cp := &checkpoint.Checkpoint{
		SessionID:       rc.sessionID,
		AgentID:         a.ID(),
		Iteration:       rc.iteration,
		Final:           final,
		Messages:        cloneMessagesForCheckpoint(messages),
		SessionMsgCount: rc.br.sessionMsgCount,
		Usage:           rc.totalUsage,
		Budget:          &checkpoint.TokenBudget{Limit: rc.tracker.Budget(), Consumed: rc.tracker.Consumed()},
		Estimated:       rc.estimated,
	}
	if final {
		cp.StopReason = stopReason
	}

	if err := a.iterationStore.Save(ctx, cp); err != nil {
		slog.Warn("vage: save iteration checkpoint",
			"error", err,
			"session_id", rc.sessionID,
			"iteration", rc.iteration,
			"final", final)
		if a.checkpointFailureCB != nil {
			a.checkpointFailureCB(ctx, rc.sessionID, err)
		}
		return
	}

	a.dispatch(ctx, schema.NewEvent(schema.EventCheckpointWritten, a.ID(), rc.sessionID,
		schema.CheckpointWrittenData{
			CheckpointID:  cp.ID,
			Sequence:      cp.Sequence,
			Iteration:     cp.Iteration,
			Final:         cp.Final,
			StopReason:    cp.StopReason,
			MessagesCount: len(cp.Messages),
			TotalTokens:   cp.Usage.TotalTokens,
		}))
}

// cloneMessagesForCheckpoint copies the top-level slice; schema.Message
// internals are immutable post-creation by TaskAgent convention.
func cloneMessagesForCheckpoint(in []schema.Message) []schema.Message {
	if len(in) == 0 {
		return nil
	}
	out := make([]schema.Message, len(in))
	copy(out, in)
	return out
}

// Resume re-enters the ReAct loop for sessionID using the latest stored
// IterationStore checkpoint.
//
// Errors:
//   - ErrInterruptConfig when the interrupt store/policy pair is broken.
//   - checkpoint.ErrInvalidArgument when no IterationStore is configured
//     or when the latest checkpoint references a different agent.
//   - checkpoint.ErrCheckpointNotFound when the session has no checkpoints.
//   - checkpoint.ErrAlreadyFinal when the latest checkpoint is Final ==
//     true. Callers can distinguish this from a successful resume to
//     decide whether to surface the stored response (via Load).
//
// Resume bypasses input guards (the original Run already vetted the
// input). Output guards run on the resumed final response. Tool result
// guards continue to run on every fresh tool execution.
//
// Like the other entry points it rejects a broken interrupt configuration
// with ErrInterruptConfig before touching the store: a resumed turn can hit
// the interrupt gate, and an incompletely configured agent must not pay for
// a checkpoint load, lease or tool side effect before failing.
//
// The agent middleware chain (WithMiddleware) does not run here: a resume
// continues a run that already passed through it, and re-entering the chain
// mid-run would let a short-circuiting middleware discard work the checkpoint
// already paid for.
func (a *Agent) Resume(ctx context.Context, sessionID string) (*schema.RunResponse, error) {
	policy := policyResume

	ctx = bindRunValues(ctx, policy)
	ctx = schema.WithEventDispatcher(ctx, a.hookManager.Dispatch)
	ctx = schema.WithSessionID(ctx, sessionID)

	if _, err := a.preflightEntry(ctx, policy, nil); err != nil {
		return nil, err
	}
	if a.iterationStore == nil {
		return nil, fmt.Errorf("%w: no IterationStore configured", checkpoint.ErrInvalidArgument)
	}
	if sessionID == "" {
		return nil, fmt.Errorf("%w: session id is empty", checkpoint.ErrInvalidArgument)
	}

	cp, err := a.iterationStore.Load(ctx, sessionID, "")
	if err != nil {
		return nil, err
	}
	if cp.AgentID != "" && cp.AgentID != a.ID() {
		return nil, fmt.Errorf("%w: checkpoint agent %q does not match this agent %q",
			checkpoint.ErrInvalidArgument, cp.AgentID, a.ID())
	}
	if cp.Final {
		return nil, checkpoint.ErrAlreadyFinal
	}

	effectiveSessionID := cp.SessionID
	if effectiveSessionID != sessionID {
		slog.Warn("vage: resume session id differs from checkpoint",
			"requested_session_id", sessionID,
			"checkpoint_session_id", cp.SessionID)
	}

	p := a.resolveRunParams(nil)
	// Older snapshots only recorded provider usage.
	consumed := cp.Usage.TotalTokens
	if cp.Budget != nil {
		p.runTokenBudget = cp.Budget.Limit
		consumed = cp.Budget.Consumed
	}
	agentID := a.ID()

	rc := &runContext{
		sessionID:  effectiveSessionID,
		start:      time.Now(),
		tracker:    newBudgetTrackerAt(p.runTokenBudget, consumed),
		totalUsage: cp.Usage,
		estimated:  cp.Estimated,
		br: buildResult{
			messages:        cp.Messages,
			sessionMsgCount: cp.SessionMsgCount,
		},
		// reqMsgs left nil: the original user input was already promoted
		// to working memory in the (eventually called) finalize of the
		// resumed Run; storeAndPromoteMessages skips the request loop
		// when reqMsgs is empty.
		reqMsgs: nil,
	}

	a.dispatch(ctx, schema.NewEvent(schema.EventAgentStart, agentID, rc.sessionID, schema.AgentStartData{}))

	// Prompt caching needs no preparation here: it travels as request-level
	// intent that runResumeLoop sets on every outbound request, and the
	// protocol caller renders the vendor breakpoints.
	messages := cp.Messages
	aiTools := a.toolsForRun(p, rc.sessionID)

	startIter := cp.Iteration + 1
	return a.runResumeLoop(ctx, rc, p, messages, aiTools, startIter)
}

// runResumeLoop re-enters the shared ReAct skeleton at a resumed iteration
// index using the synchronous execution mode, so a resumed run drives the
// exact same loop, checkpoint write points and finalize path as a fresh Run —
// only the starting iteration differs. Errors from chat completion or
// empty-choices responses propagate up to the Resume caller, same contract as
// Run.
func (a *Agent) runResumeLoop(
	ctx context.Context,
	rc *runContext,
	p runParams,
	messages []schema.Message,
	aiTools []schema.ToolDef,
	startIter int,
) (*schema.RunResponse, error) {
	mode := &syncMode{a: a, ctx: ctx}
	stopReason, err := a.runReactLoop(ctx, rc, p, messages, aiTools, mode, startIter)
	if err != nil {
		return nil, err
	}

	rc.reactRan = true
	rc.stopReason = stopReason

	return a.finalizeRun(ctx, rc, a.draftResponse(rc)), nil
}
