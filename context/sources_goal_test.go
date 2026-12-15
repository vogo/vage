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
	"errors"
	"strings"
	"testing"

	"github.com/vogo/largemodel/schema"
	"github.com/vogo/vage/session/goal"
	"github.com/vogo/vage/session/tree"
)

func TestGoalBudgetAndIsolation(t *testing.T) {
	s := tree.NewMapTreeStore()
	ctx := t.Context()
	_, err := s.Apply(ctx, "s", tree.Batch{RequestID: "1", Changes: []tree.Change{{Op: "create", Title: "A", Constraints: []string{"run no commands"}}, {Op: "create", Title: "unrelated"}}})
	if err != nil {
		t.Fatal(err)
	}
	tr, err := goal.Read(ctx, s, "s")
	if err != nil {
		t.Fatal(err)
	}
	ctx = goal.WithScope(ctx, goal.Scope{Tree: tr, Selected: tr.Focus()})
	in := BuildInput{Protocol: schema.ProtocolOpenAIChat, SessionID: "s"}
	specialist := NewDefaultBuilder(WithSource(GoalSource{}))
	result, err := specialist.Build(ctx, in)
	if err != nil || len(result.Messages) != 1 {
		t.Fatal(result, err)
	}
	text := result.Messages[0].Text()
	if !strings.Contains(text, "run no commands") || strings.Contains(text, "unrelated") {
		t.Fatal(text)
	}
	primary := NewDefaultBuilder(WithSources(GoalSource{}, GoalSource{Directory: true}))
	result, err = primary.Build(ctx, in)
	if err != nil || len(result.Messages) != 2 || !strings.Contains(result.Messages[1].Text(), "unrelated") {
		t.Fatal(result, err)
	}
	in.Budget = 2
	if _, err := primary.Build(ctx, in); !errors.Is(err, ErrFixedContentExceedsBudget) {
		t.Fatal(err)
	}
}

func TestHandoffVersionIsolation(t *testing.T) {
	s := tree.NewMapTreeStore()
	ctx := t.Context()
	if _, err := s.Apply(ctx, "s", tree.Batch{RequestID: "1", Changes: []tree.Change{{Op: "create", Title: "A"}}}); err != nil {
		t.Fatal(err)
	}
	tr, err := goal.Read(ctx, s, "s")
	if err != nil {
		t.Fatal(err)
	}
	ctx = goal.WithScope(ctx, goal.Scope{Tree: tr, Selected: tr.Focus()})
	src := GoalSummarySource{}
	for _, rev := range []uint64{1, 2} {
		scoped := WithGoalHistory(ctx, tr.Focus().ID, rev, `{"outcomes":["result"]}`)
		res, err := src.Fetch(scoped, FetchInput{SessionID: "s", Protocol: schema.ProtocolOpenAIChat})
		if err != nil || (len(res.Messages) == 1) != (rev == 1) {
			t.Fatal(res, err)
		}
		if r, err := src.Fetch(scoped, FetchInput{SessionID: "other", Protocol: schema.ProtocolOpenAIChat}); err != nil || len(r.Messages) > 0 {
			t.Fatal(r, err)
		}
		if r, err := (&SessionMemorySource{}).Fetch(scoped, FetchInput{}); err != nil || r.Report.Note != "request owns goal history" {
			t.Fatal(r, err)
		}
	}
}
