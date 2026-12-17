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

package tree

import (
	"context"
	"errors"
	"os"
	"reflect"
	"testing"
)

func TestGoalStore(t *testing.T) {
	for _, kind := range []string{"map", "file"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			open := func() GoalStore {
				if kind == "map" {
					return NewMapTreeStore(WithMapPromoter(NoopPromoter{}))
				}
				s, err := NewFileTreeStore(dir, WithFilePromoter(NoopPromoter{}))
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			s := open()
			var version uint64
			read := func() *SessionTree {
				t.Helper()
				tr, err := s.GetTree(ctx, "s")
				if err != nil {
					t.Fatal(err)
				}
				if err = tr.ValidateGoals(); err != nil {
					t.Fatal(err)
				}
				if version != tr.Version {
					t.Fatal(tr.Version, version)
				}
				return tr
			}
			apply := func(key string, changes ...Change) string {
				t.Helper()
				b := Batch{version, key, changes}
				r, err := s.Apply(ctx, "s", b)
				if err != nil {
					t.Fatal(key, err)
				}
				version++
				if r.Version != version {
					t.Fatal(r)
				}
				if again, err := s.Apply(ctx, "s", b); err != nil || !reflect.DeepEqual(again, r) {
					t.Fatal(again, err)
				}
				return r.ID
			}
			a := apply("a", Change{Op: "create", Title: "A", Constraints: []string{"read only"}, Acceptance: []string{"test"}})
			b := apply("b", Change{Op: "create", Title: "A", Select: true})
			if read().Focus().ID != b {
				t.Fatal("wrong focus")
			}
			if _, err := s.Apply(ctx, "s", Batch{version, "bad", []Change{{Op: "pause", ID: b}, {Op: "resume", ID: "missing"}}}); !errors.Is(err, ErrNotFound) {
				t.Fatal(err)
			}
			if read().Nodes[b].Status != StatusActive {
				t.Fatal("partial update")
			}
			if _, err := s.Apply(ctx, "s", Batch{version, "a", []Change{{Op: "pause", ID: b}}}); !errors.Is(err, ErrConflict) {
				t.Fatal(err)
			}
			if _, err := s.Apply(ctx, "s", Batch{0, "stale", []Change{{Op: "pause", ID: b}}}); !errors.Is(err, ErrConflict) {
				t.Fatal(err)
			}
			apply("select", Change{Op: "select", ID: a})
			plan := apply("p", Change{Op: "plan", ID: a, Revision: 1, Title: "plan", Steps: []Step{{ID: "1", Title: "task"}}})
			step := read().Nodes[plan].Children[0]
			apply("cur", Change{Op: "cursor", ID: step})
			apply("swap", Change{Op: "pause", ID: a}, Change{Op: "select", ID: b})
			apply("restore", Change{Op: "resume", ID: a})
			if read().Cursor != step {
				t.Fatal("lost bookmark")
			}
			if _, err := s.PromoteNode(ctx, "s", plan); err != nil || read().Nodes[step].Promoted {
				t.Fatal("active fold", err)
			}
			apply("done", Change{Op: "task", ID: step, Status: StatusDone})
			if _, err := s.PromoteNode(ctx, "s", plan); err != nil {
				t.Fatal(err)
			}
			version++
			if !read().Nodes[step].Promoted {
				t.Fatal("missing fold")
			}
			apply("ev", Change{Op: "evidence", ID: a, Revision: 1, Criterion: "test", Ref: "build:1"})
			apply("change", Change{Op: "pause", ID: b}, Change{Op: "refine", ID: a, Objective: "DB"})
			read().Nodes[a].Goal.Constraints[0] = "oops"
			if kind == "file" {
				s = open()
			}
			tr := read()
			if tr.Nodes[a].Revision != 2 || tr.Nodes[a].Goal.Constraints[0] != "read only" || tr.Cursor != a || tr.Nodes[b].Status != StatusPaused {
				t.Fatal(tr)
			}
			if _, err := s.Apply(ctx, "s", Batch{version, "stale-evidence", []Change{{Op: "complete", ID: a}}}); !errors.Is(err, ErrTransition) {
				t.Fatal(err)
			}
			apply("finish", Change{Op: "evidence", ID: a, Revision: 2, Criterion: "test", Ref: "build:2"}, Change{Op: "complete", ID: a})
			if read().Focus() != nil {
				t.Fatal("completed focus")
			}
			apply("resume", Change{Op: "resume", ID: b})
			c := apply("replace", Change{Op: "replace", ID: b, Title: "C"})
			if read().Nodes[b].Status != StatusSuperseded || read().Focus().ID != c {
				t.Fatal("replace")
			}
			if err := s.SetCursor(ctx, "s", b); !errors.Is(err, ErrManaged) {
				t.Fatal(err)
			}
			if _, err := s.UpdateNode(ctx, "s", TreeNode{ID: c, Title: "override"}); !errors.Is(err, ErrManaged) {
				t.Fatal(err)
			}
			_, release, err := s.Lease(ctx, "s")
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			if kind == "file" {
				s = open()
			}
			if _, err = s.Apply(ctx, "s", Batch{version, "busy", []Change{{Op: "cancel", ID: c}}}); !errors.Is(err, ErrBusy) {
				t.Fatal(err)
			}
		})
	}
}

func TestUpgradeGoals(t *testing.T) {
	ctx := context.Background()
	s, err := NewFileTreeStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, err := s.CreateTree(ctx, "s", TreeNode{Title: "legacy"})
	if err != nil {
		t.Fatal(err)
	}
	task, err := s.AddNode(ctx, "s", root.ID, TreeNode{Title: "old", Type: NodeSubtask})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Apply(ctx, "s", Batch{0, "upgrade", []Change{{Op: "upgrade"}}}); err != nil {
		t.Fatal(err)
	}
	tr, err := s.GetTree(ctx, "s")
	if err != nil || tr.Focus().ID != root.ID || tr.Nodes[task.ID].Depth != 2 || tr.Nodes[task.ID].Type != NodeSubtask || !tr.Focus().Goal.ReadOnly {
		t.Fatal(tr, err)
	}
	if _, err = os.Stat(s.treePath("s") + ".legacy"); err != nil {
		t.Fatal(err)
	}
}

func TestCompactionEvents(t *testing.T) {
	f, err := NewFileTreeStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []GoalStore{NewMapTreeStore(), f} {
		ctx := t.Context()
		var version, event uint64
		apply := func(key string, want bool, changes ...Change) string {
			b := Batch{RequestID: key, Expected: version, Changes: changes}
			r, e := s.Apply(ctx, "case", b)
			if e != nil {
				t.Fatal(key, e)
			}
			if _, e = s.Apply(ctx, "case", b); e != nil {
				t.Fatal(e)
			}
			version++
			if want {
				event = version
			}
			tr, e := s.GetTree(ctx, "case")
			if e != nil || tr.LastCompactionEventVersion != event || tr.Version != version {
				t.Fatal(key, tr, e)
			}
			return r.ID
		}
		a := apply("a", false, Change{Op: "create", Title: "same"})
		b := apply("b", false, Change{Op: "create", Title: "same"})
		apply("same", false, Change{Op: "select", ID: a})
		apply("switch", true, Change{Op: "select", ID: b})
		apply("compound", true, Change{Op: "pause", ID: b}, Change{Op: "refine", ID: a, Constraints: []string{"read"}}, Change{Op: "select", ID: a})
		apply("noop", false, Change{Op: "refine", ID: a, Constraints: []string{"read"}})
		apply("progress", false, Change{Op: "progress", ID: a, Reason: "test"})
		apply("block", true, Change{Op: "block", ID: a, Reason: "no input"})
		apply("resume", true, Change{Op: "resume", ID: b})
		apply("complete", true, Change{Op: "complete", ID: b, Approved: true})
		apply("replace", true, Change{Op: "replace", ID: a, Title: "new", Objective: "new"})
		tr, _ := s.GetTree(ctx, "case")
		apply("cancel", true, Change{Op: "cancel", ID: tr.Focus().ID})
	}
}

func TestGoalPreviewMatchesCommit(t *testing.T) {
	ctx := t.Context()
	s := NewMapTreeStore()
	changes := []Change{{Op: "create", Title: "A"}, {Op: "refine", ID: "$new", Objective: "updated"}, {Op: "replace", ID: "$new", Title: "B"}, {Op: "pause", ID: "$new"}, {Op: "resume", ID: "$new"}}
	p, err := PreviewGoals(&SessionTree{SessionID: "s"})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, c := range changes {
		id, err := p.Step(c)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	r, err := s.Apply(ctx, "s", Batch{RequestID: "batch", Changes: changes})
	if err != nil {
		t.Fatal(err)
	}
	tr, err := s.GetTree(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	v := p.View()
	if v.Version != tr.Version || v.LastCompactionEventVersion != tr.LastCompactionEventVersion || len(v.Receipts) != 0 || v.Focus().ID != ids[2] || tr.Focus().ID != r.IDs[2] {
		t.Fatal("cursor, event or receipt mismatch")
	}
	for i, id := range ids {
		a, b := v.Nodes[id], tr.Nodes[r.IDs[i]]
		if a.Title != b.Title || a.Status != b.Status || a.Revision != b.Revision || a.Goal.Objective != b.Goal.Objective {
			t.Fatal(i, a, b)
		}
	}
}
