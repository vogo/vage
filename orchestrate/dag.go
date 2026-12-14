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

package orchestrate

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/vogo/largemodel/schema"
)

// ExecuteDAG runs a DAG of nodes with the given config and initial request.
func ExecuteDAG(ctx context.Context, cfg DAGConfig, nodes []Node, req *schema.RunRequest) (*DAGResult, error) {
	g, err := CompileDAG(cfg, nodes)
	if err != nil {
		return nil, err
	}
	return g.Execute(ctx, req)
}

// Only the scheduling loop mutates execution state. Workers publish one
// completion each, including when admission to a resource fails.
type dagExecutor struct {
	*CompiledDAG
	req         *schema.RunRequest
	result      *DAGResult
	executionID string
	timeline    *timelineTracker
	resMgr      *resourceManager
	bpCtrl      *backpressureController
	pq          *priorityQueue
	fifo        []string
	inDegree    map[string]int
	active      int
	doneCh      chan nodeCompletion
	parentCtx   context.Context
	ctx         context.Context
	cancel      context.CancelFunc
}

type nodeCompletion struct {
	nodeID  string
	resp    *schema.RunResponse
	err     error
	latency time.Duration
}

func (de *dagExecutor) run() (*DAGResult, error) {
	for _, n := range de.nodes {
		if de.inDegree[n.ID] == 0 && de.result.NodeStatus[n.ID] == NodePending {
			de.enqueue(n.ID)
		}
	}
	rollback, err := de.schedule()
	de.cancel()
	// An early exit freezes the answer before late commits are reconciled.
	var outputs map[string]*schema.RunResponse
	if err == nil {
		outputs = de.outputs()
	}
	// An in-flight side effect can commit even after cancellation. Account
	// for every response before deciding which nodes need compensation.
	for de.active > 0 {
		de.record(<-de.doneCh)
	}
	if rollback {
		rollbackErr := executeBackwardCompensation(de.parentCtx, de.cfg.CompensateCfg, de.nodes, de.result)
		if cleanup := de.invalidateCompensated(); cleanup != nil {
			err = errors.Join(err, fmt.Errorf("orchestrate: invalidate compensated checkpoints: %w", cleanup))
		}
		err = errors.Join(err, rollbackErr)
	}
	de.result.Timeline = de.timeline.result()
	if err != nil {
		return de.result, err
	}
	return de.finalize(outputs)
}

func (de *dagExecutor) schedule() (rollback bool, err error) {
	for {
		if err := de.dispatchReady(); err != nil {
			return false, err
		}
		if err := de.ctx.Err(); err != nil {
			return false, err
		}
		if de.active == 0 {
			return false, nil
		}
		select {
		case <-de.ctx.Done():
			return false, de.ctx.Err()
		case comp := <-de.doneCh:
			status := de.record(comp)
			if status == NodeFailed {
				rollback = de.cfg.ErrorStrategy == Compensate && de.cfg.CompensateCfg != nil
				return rollback, fmt.Errorf("orchestrate: node %q failed: %w", comp.nodeID, comp.err)
			}
			if status == NodeDone && de.cfg.EarlyExitFunc != nil && de.cfg.EarlyExitFunc(comp.nodeID, comp.resp) {
				return false, nil
			}
			de.propagateDownstream(comp.nodeID)
		}
	}
}

func (de *dagExecutor) record(c nodeCompletion) NodeStatus {
	de.active--
	if de.bpCtrl != nil {
		de.bpCtrl.observe(c.latency)
	}
	status := NodeDone
	if c.err != nil {
		status = NodeFailed
		if de.cfg.ErrorStrategy == Skip && de.nodeMap[c.nodeID].Optional {
			status = NodeSkipped
		}
	} else {
		de.result.NodeResults[c.nodeID] = c.resp
		if c.resp.Usage != nil {
			if de.result.Usage == nil {
				de.result.Usage = &schema.Usage{}
			}
			de.result.Usage.Add(c.resp.Usage)
		}
		de.saveCheckpoint(c.nodeID, c.resp)
	}
	de.result.NodeStatus[c.nodeID] = status
	de.timeline.recordEnd(c.nodeID, status)
	if h := de.cfg.EventHandler; h != nil {
		// Events report the attempt outcome even when policy skips a failure.
		if c.err != nil {
			h.OnNodeComplete(c.nodeID, NodeFailed, c.err)
		} else {
			h.OnNodeComplete(c.nodeID, NodeDone, nil)
		}
	}
	return status
}

func (de *dagExecutor) propagateDownstream(id string) {
	for _, child := range de.downstream[id] {
		de.inDegree[child]--
		if de.inDegree[child] == 0 && de.result.NodeStatus[child] == NodePending {
			de.enqueue(child)
		}
	}
}

func (de *dagExecutor) enqueue(id string) {
	if de.pq != nil {
		de.pq.push(id, de.nodeMap[id].Priority)
	} else {
		de.fifo = append(de.fifo, id)
	}
}

func (de *dagExecutor) dispatchReady() error {
	limit := de.cfg.MaxConcurrency
	if de.bpCtrl != nil && (limit <= 0 || de.bpCtrl.currentConcurrency() < limit) {
		limit = de.bpCtrl.currentConcurrency()
	}
	for (limit <= 0 || de.active < limit) && de.ctx.Err() == nil {
		var id string
		switch {
		case len(de.fifo) > 0:
			id, de.fifo = de.fifo[0], de.fifo[1:]
		case de.pq != nil && !de.pq.empty():
			id = de.pq.pop()
		default:
			return nil
		}
		if err := de.start(de.nodeMap[id]); err != nil {
			return err
		}
	}
	return nil
}

func (de *dagExecutor) start(node *Node) error {
	id := node.ID
	if node.Condition != nil {
		up := make(map[string]*schema.RunResponse, len(node.Deps))
		for _, dep := range node.Deps {
			up[dep] = de.result.NodeResults[dep]
		}
		if !node.Condition(up) {
			de.result.NodeStatus[id] = NodeSkipped
			de.timeline.recordStart(id)
			de.timeline.recordEnd(id, NodeSkipped)
			de.propagateDownstream(id)
			return nil
		}
	}
	if de.cfg.ReplayMode {
		return fmt.Errorf("orchestrate: missing replay checkpoint for node %q", id)
	}
	de.active++
	de.result.NodeStatus[id] = NodeRunning
	de.timeline.recordStart(id)
	req, err := buildNodeInput(node, de.req, de.result.NodeResults)
	if err != nil {
		de.doneCh <- nodeCompletion{nodeID: id, err: err}
		return nil
	}
	if h := de.cfg.EventHandler; h != nil {
		h.OnNodeStart(id)
	}
	go func() {
		start := time.Now()
		resp, err := de.runNode(node, req)
		de.doneCh <- nodeCompletion{nodeID: id, resp: resp, err: err, latency: time.Since(start)}
	}()
	return nil
}

func (de *dagExecutor) runNode(node *Node, req *schema.RunRequest) (*schema.RunResponse, error) {
	if err := de.resMgr.acquire(de.ctx, node.ResourceTags); err != nil {
		return nil, err
	}
	defer de.resMgr.release(node.ResourceTags)
	if err := de.ctx.Err(); err != nil {
		return nil, err
	}
	resp, err := runAttempts(de.ctx, node, req)
	cfg := de.cfg.CompensateCfg
	if err == nil || de.ctx.Err() != nil || errors.Is(err, ErrInterruptedRunner) {
		return resp, err
	}
	if de.cfg.ErrorStrategy != Compensate || cfg == nil || cfg.Strategy != ForwardRecovery {
		return resp, err
	}
	if h := de.cfg.EventHandler; h != nil {
		h.OnNodeComplete(node.ID, NodeFailed, err)
	}
	recovered, recoveryErr := executeForwardRecovery(de.ctx, cfg, node, req)
	if recoveryErr != nil {
		return nil, errors.Join(err, recoveryErr)
	}
	return recovered, nil
}

func runAttempts(ctx context.Context, node *Node, req *schema.RunRequest) (*schema.RunResponse, error) {
	maxAttempts := max(node.Retries+1, 1)

	var lastErr error
	for attempt := range maxAttempts {
		resp, err := runWithTimeout(ctx, node, req)
		if err == nil && resp != nil {
			return resp, nil
		}
		if err == nil {
			lastErr = fmt.Errorf("nil response from node %q", node.ID)
		} else {
			lastErr = err
			// A suspended runner is not retryable: re-running it is not
			// ResumeInterrupt and can persist a second pending record.
			if errors.Is(err, ErrInterruptedRunner) {
				break
			}
		}

		// Retry with backoff if not last attempt.
		if attempt < maxAttempts-1 {
			backoff := time.Duration(1<<uint(attempt)) * 100 * time.Millisecond
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(backoff):
			}
		}
	}

	return nil, lastErr
}

func (de *dagExecutor) outputs() map[string]*schema.RunResponse {
	termResults := make(map[string]*schema.RunResponse)
	for id := range de.terminalNodes {
		if de.result.NodeStatus[id] == NodeDone {
			termResults[id] = de.result.NodeResults[id]
		}
	}

	// If no terminal nodes completed (e.g. early exit before they ran),
	// fall back to all completed node results.
	if len(termResults) == 0 {
		for id, status := range de.result.NodeStatus {
			if status == NodeDone {
				termResults[id] = de.result.NodeResults[id]
			}
		}
	}

	return termResults
}

func (de *dagExecutor) finalize(termResults map[string]*schema.RunResponse) (*DAGResult, error) {
	agg := de.cfg.Aggregator
	if agg == nil {
		agg = ConcatMessagesAggregator()
	}

	finalOutput, err := agg.Aggregate(de.parentCtx, termResults)
	if err != nil {
		return de.result, fmt.Errorf("orchestrate: aggregation failed: %w", err)
	}
	de.result.FinalOutput = finalOutput

	return de.result, nil
}

// runWithTimeout runs a node's runner with an optional per-node timeout.
func runWithTimeout(ctx context.Context, node *Node, req *schema.RunRequest) (*schema.RunResponse, error) {
	return runRunnerWithTimeout(ctx, fmt.Sprintf("node %q", node.ID), node.Timeout, node.Runner, req)
}

func buildNodeInput(node *Node, originalReq *schema.RunRequest, results map[string]*schema.RunResponse) (*schema.RunRequest, error) {
	if node.InputMapper != nil {
		upstreamResults := make(map[string]*schema.RunResponse, len(node.Deps))
		for _, dep := range node.Deps {
			upstreamResults[dep] = results[dep]
		}
		mapped, err := node.InputMapper(upstreamResults)
		if err != nil {
			return nil, fmt.Errorf("orchestrate: InputMapper for node %q: %w", node.ID, err)
		}
		return mapped, nil
	}

	if len(node.Deps) == 0 {
		return originalReq, nil
	}

	if len(node.Deps) == 1 {
		depResp := results[node.Deps[0]]
		if depResp != nil {
			return &schema.RunRequest{
				Messages:  depResp.Messages,
				SessionID: originalReq.SessionID,
				Options:   originalReq.Options,
				Metadata:  originalReq.Metadata,
			}, nil
		}
		return originalReq, nil
	}

	// Multiple deps: concatenate messages in Deps declaration order.
	var msgs []schema.Message
	for _, dep := range node.Deps {
		if r := results[dep]; r != nil {
			msgs = append(msgs, r.Messages...)
		}
	}
	return &schema.RunRequest{
		Messages:  msgs,
		SessionID: originalReq.SessionID,
		Options:   originalReq.Options,
		Metadata:  originalReq.Metadata,
	}, nil
}

func detectCycle(nodes []Node) error {
	const (
		white = 0
		gray  = 1
		black = 2
	)

	color := make(map[string]int)
	adj := make(map[string][]string)
	for _, n := range nodes {
		color[n.ID] = white
		for _, dep := range n.Deps {
			adj[dep] = append(adj[dep], n.ID)
		}
	}

	var visit func(id string) error
	visit = func(id string) error {
		color[id] = gray
		for _, next := range adj[id] {
			switch color[next] {
			case gray:
				return fmt.Errorf("orchestrate: cycle detected involving node %q", next)
			case white:
				if err := visit(next); err != nil {
					return err
				}
			}
		}
		color[id] = black
		return nil
	}

	for _, n := range nodes {
		if color[n.ID] == white {
			if err := visit(n.ID); err != nil {
				return err
			}
		}
	}
	return nil
}
