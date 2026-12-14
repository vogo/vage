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
	"log/slog"

	"github.com/vogo/largemodel/schema"
	"github.com/vogo/vage/interrupt"
)

// The durable successor retires old decisions even if Complete failed.
// A lease we already hold must not be reacquired or released as Ready.
func (a *Agent) finishSuperseded(ctx context.Context, old, succ *interrupt.Record, owner string) (*schema.RunResponse, error) {
	if old.Status != interrupt.StatusCompleted {
		a.completeSuperseded(ctx, old.ID, succ.ID, owner)
	}
	if succ.Status == interrupt.StatusCompleted {
		return nil, interrupt.ErrAlreadyCompleted
	}
	return &schema.RunResponse{SessionID: old.SessionID, StopReason: schema.StopReasonInterrupted, Interrupt: interruptDescriptorFromRecord(succ)}, nil
}

func (a *Agent) completeSuperseded(ctx context.Context, id, succID, owner string) {
	if owner == "" {
		owner = generateLeaseOwner()
		if _, err := a.interruptStore.AcquireLease(ctx, id, owner, a.interruptLeaseTTL); err != nil {
			if !errors.Is(err, interrupt.ErrAlreadyCompleted) {
				slog.Error("vage: could not lease superseded interrupt", "error", err, "interrupt_id", id, "successor_id", succID)
			}
			return
		}
	}
	if err := a.interruptStore.Complete(ctx, id, owner); err != nil {
		slog.Error("vage: complete superseded interrupt", "error", err, "interrupt_id", id, "successor_id", succID)
	}
}

// The caller holds the predecessor lease. Copy continuation fields only,
// so decisions and lease ownership cannot carry over to a new policy.
func (a *Agent) supersedeInterrupt(ctx context.Context, old *interrupt.Record, owner string, pending []string, snap interrupt.PolicySnapshot) (*schema.RunResponse, error) {
	newRec := &interrupt.Record{
		SessionID:       old.SessionID,
		AgentID:         old.AgentID,
		Protocol:        old.Protocol,
		ToolCalls:       old.ToolCalls,
		Messages:        old.Messages,
		SessionMsgCount: old.SessionMsgCount,
		Params:          old.Params,
		Iteration:       old.Iteration,
		Usage:           old.Usage,
		Estimated:       old.Estimated,
		TokensConsumed:  old.TokensConsumed,
		Pending:         pending,
		Policy:          snap,
		Supersedes:      old.ID,
	}
	if err := a.interruptStore.Create(ctx, newRec); err != nil {
		_ = a.interruptStore.ReleaseLease(ctx, old.ID, owner)
		return nil, err
	}
	a.completeSuperseded(ctx, old.ID, newRec.ID, owner)
	desc := interruptDescriptorFromRecord(newRec)
	a.dispatch(ctx, interruptCreatedEvent(a.ID(), old.SessionID, old.Iteration, desc))
	slog.Info("vage: interrupt superseded", "old_id", old.ID, "new_id", newRec.ID)
	return &schema.RunResponse{
		SessionID:  old.SessionID,
		StopReason: schema.StopReasonInterrupted,
		Interrupt:  desc,
	}, nil
}
