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
	"fmt"
	"maps"
	"math"
	"slices"

	"github.com/vogo/largemodel/schema"
)

// CompiledDAG owns a reusable topology. Runners, stores and callbacks
// remain shared and must support concurrent use for concurrent executions.
type CompiledDAG struct {
	cfg           DAGConfig
	nodes         []Node
	nodeMap       map[string]*Node
	downstream    map[string][]string
	degrees       map[string]int
	terminalNodes map[string]bool
}

// CompileDAG validates and snapshots a graph for repeated execution.
func CompileDAG(cfg DAGConfig, nodes []Node) (*CompiledDAG, error) {
	if err := ValidateDAG(nodes); err != nil {
		return nil, err
	}
	for tag, n := range cfg.ResourceLimits {
		if n <= 0 {
			return nil, fmt.Errorf("orchestrate: invalid concurrency limit for %q: %d", tag, n)
		}
	}
	for tag, rate := range cfg.ResourceRateLimits {
		if !(rate > 0) || math.IsInf(rate, 0) {
			return nil, fmt.Errorf("orchestrate: invalid rate for %q: %g", tag, rate)
		}
	}
	cfg.ResourceLimits = maps.Clone(cfg.ResourceLimits)
	cfg.ResourceRateLimits = maps.Clone(cfg.ResourceRateLimits)
	if cfg.CompensateCfg != nil {
		c := *cfg.CompensateCfg
		cfg.CompensateCfg = &c
	}
	if cfg.BackpressureCfg != nil {
		c := *cfg.BackpressureCfg
		cfg.BackpressureCfg = &c
	}
	nodes = slices.Clone(nodes)
	var priorities map[string]int
	if cfg.PriorityScheduling && cfg.CriticalPathAuto {
		priorities = ComputeCriticalPath(nodes)
	}
	downstream, degrees := buildDAGMaps(nodes)
	graph := &CompiledDAG{
		cfg:           cfg,
		nodes:         nodes,
		nodeMap:       make(map[string]*Node, len(nodes)),
		downstream:    downstream,
		degrees:       degrees,
		terminalNodes: make(map[string]bool),
	}
	for i := range nodes {
		n := &nodes[i]
		n.Deps = slices.Clone(n.Deps)
		n.ResourceTags = slices.Clone(n.ResourceTags)
		slices.Sort(n.ResourceTags)
		n.ResourceTags = slices.Compact(n.ResourceTags)
		if n.Priority == 0 {
			n.Priority = priorities[n.ID]
		}
		graph.nodeMap[n.ID] = n
		if len(downstream[n.ID]) == 0 {
			graph.terminalNodes[n.ID] = true
		}
	}
	return graph, nil
}

// Execute allocates independent scheduling and checkpoint state for this run.
func (g *CompiledDAG) Execute(ctx context.Context, req *schema.RunRequest) (*DAGResult, error) {
	result := &DAGResult{
		NodeResults: make(map[string]*schema.RunResponse, len(g.nodes)),
		NodeStatus:  make(map[string]NodeStatus, len(g.nodes)),
	}
	if len(g.nodes) == 0 {
		result.FinalOutput = &schema.RunResponse{Messages: req.Messages, SessionID: req.SessionID}
		return result, nil
	}
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	de := &dagExecutor{
		CompiledDAG: g,
		req:         req,
		result:      result,
		inDegree:    maps.Clone(g.degrees),
		parentCtx:   ctx,
		ctx:         child,
		cancel:      cancel,
		timeline:    newTimelineTracker(),
		doneCh:      make(chan nodeCompletion, len(g.nodes)),
	}
	if g.cfg.PriorityScheduling {
		de.pq = newPriorityQueue()
	}
	if g.cfg.BackpressureCfg != nil {
		de.bpCtrl = newBackpressureController(g.cfg.BackpressureCfg)
	}
	if len(g.cfg.ResourceLimits)+len(g.cfg.ResourceRateLimits) > 0 {
		de.resMgr = newResourceManager(g.cfg.ResourceLimits, g.cfg.ResourceRateLimits)
	}
	if err := de.restore(); err != nil {
		return nil, err
	}
	return de.run()
}
