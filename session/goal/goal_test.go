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

package goal

import (
	"errors"
	"strings"
	"testing"

	"github.com/vogo/vage/session/tree"
)

func TestGoalDirectoryAndCapacity(t *testing.T) {
	s := tree.NewMapTreeStore()
	ctx := t.Context()
	inputs := make([]tree.Change, tree.MaxNodes-1)
	for i := range inputs {
		inputs[i] = tree.Change{Op: "create", Title: "多目标会话"}
	}
	inputs[len(inputs)-1].Select = true
	r, err := s.Apply(ctx, "s", tree.Batch{RequestID: "create", Changes: inputs})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Apply(ctx, "s", tree.Batch{Expected: 1, RequestID: "full", Changes: []tree.Change{{Op: "pause", ID: r.ID}, {Op: "create", Title: "overflow"}}}); !errors.Is(err, tree.ErrTreeFull) {
		t.Fatal(err)
	}
	tr, err := Read(ctx, s, "s")
	if err != nil {
		t.Fatal(err)
	}
	if len(List(tr).Items) != len(inputs) || tr.Version != 1 || tr.Focus().ID != r.ID {
		t.Fatal("partial commit")
	}
	summary := WorkingSet(tr, 512)
	if len(summary) > 512 || !strings.Contains(summary, r.ID) || !strings.Contains(summary, "goal_list") {
		t.Fatal(summary)
	}
}

func TestGoalLegacyRead(t *testing.T) {
	s := tree.NewMapTreeStore()
	ctx := t.Context()
	g, err := s.CreateTree(ctx, "s", tree.TreeNode{Title: "old"})
	if err != nil {
		t.Fatal(err)
	}
	task, err := s.AddNode(ctx, "s", g.ID, tree.TreeNode{Type: tree.NodeSubtask, Title: "legacy task"})
	if err != nil {
		t.Fatal(err)
	}
	tr, err := Read(ctx, s, "s")
	if err != nil || !List(tr).Legacy || len(List(tr).Items) != 1 {
		t.Fatal(err)
	}
	if _, err = s.Apply(ctx, "s", tree.Batch{RequestID: "upgrade", Changes: []tree.Change{{Op: "upgrade"}}}); err != nil {
		t.Fatal(err)
	}
	tr, err = Read(ctx, s, "s")
	if err != nil || List(tr).Legacy || tr.Owner(task.ID).ID != g.ID || len(List(tr).Items) != 1 {
		t.Fatal(err)
	}
}
