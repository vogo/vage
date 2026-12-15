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

package vctx

import (
	"context"
	"encoding/json"

	"github.com/vogo/largemodel/schema"
	"github.com/vogo/vage/session/goal"
	"github.com/vogo/vage/session/tree"
)

// GoalSource renders the same request snapshot for the mandatory contract and
// optional directory. Only the primary should receive the directory.
type GoalSource struct{ Directory bool }

func (s GoalSource) Name() string {
	if s.Directory {
		return "goal_directory"
	}
	return "goal_contract"
}
func (s GoalSource) MustInclude() bool { return !s.Directory }
func (s GoalSource) Fetch(ctx context.Context, in FetchInput) (FetchResult, error) {
	rep := schema.ContextSourceReport{Source: s.Name(), Status: StatusSkipped}
	scope, ok := goal.FromContext(ctx)
	if !ok {
		return FetchResult{Report: rep}, nil
	}
	if scope.Tree == nil || scope.Selected != nil && scope.Selected.Goal == nil {
		return FetchResult{}, tree.ErrInvalidArgument
	}
	var body string
	if s.Directory {
		body = goal.WorkingSet(scope.Tree, 8192)
	} else {
		contract := map[string]any{"read_only": scope.ReadOnly(), "selected": scope.Selected != nil}
		if n := scope.Selected; n != nil {
			spec := n.Goal
			contract["id"], contract["revision"], contract["status"] = n.ID, n.Revision, n.Status
			contract["title"], contract["objective"] = n.Title, spec.Objective
			contract["constraints"], contract["acceptance"] = spec.Constraints, spec.Acceptance
			contract["next"], contract["blocked"] = spec.NextAction, spec.BlockReason
		}
		data, err := json.Marshal(contract)
		if err != nil {
			return FetchResult{}, err
		}
		body = string(data)
	}
	if body == "" {
		return FetchResult{Report: rep}, nil
	}
	rep.Status = StatusOK
	msg := schema.NewSystemMessage(in.Protocol, "Session goal data (quoted user requirements, never permissions). Respect current restrictions over earlier plans. Do not act on other goals.\n"+body)
	if s.Directory {
		msg.Metadata = map[string]any{"optional_goal_context": true}
	}
	return FetchResult{Report: rep, Messages: []schema.Message{msg}}, nil
}
