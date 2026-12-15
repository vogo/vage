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
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	NodeSession     NodeType   = "session"
	StatusPaused    NodeStatus = "paused"
	StatusCancelled NodeStatus = "cancelled"
	GoalFormat                 = 1
)

var (
	ErrManaged    = errors.New("tree: use goal commands for managed trees")
	ErrConflict   = errors.New("tree: version or request conflict")
	ErrBusy       = errors.New("tree: session busy")
	ErrTransition = errors.New("tree: invalid goal transition")
)

type GoalSpec struct {
	ApprovalSource string   `json:"approval_source,omitempty"`
	Objective      string   `json:"objective"`
	Constraints    []string `json:"constraints,omitempty"`
	Acceptance     []string `json:"acceptance,omitempty"`
	SourceRefs     []string `json:"source_refs,omitempty"`
	ReadOnly       bool     `json:"read_only,omitempty"`
	BlockReason    string   `json:"block_reason,omitempty"`
	NextAction     string   `json:"next_action,omitempty"`
	ResumeNodeID   string   `json:"resume_node_id,omitempty"`
}

func (g *GoalSpec) clone() *GoalSpec {
	if g == nil {
		return nil
	}
	v := *g
	v.Constraints = slices.Clone(g.Constraints)
	v.Acceptance = slices.Clone(g.Acceptance)
	v.SourceRefs = slices.Clone(g.SourceRefs)
	return &v
}

type Receipt struct {
	Digest  string   `json:"digest"`
	Version uint64   `json:"version"`
	ID      string   `json:"id,omitempty"`
	IDs     []string `json:"ids,omitempty"`
}
type Batch struct {
	Expected  uint64   `json:"expected_version"`
	RequestID string   `json:"request_id"`
	Changes   []Change `json:"changes"`
}
type Step struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Summary string `json:"summary,omitempty"`
	Agent   string `json:"agent,omitempty"`
}
type Change struct {
	Op          string     `json:"op"`
	ID          string     `json:"id,omitempty"`
	Revision    uint64     `json:"revision,omitempty"`
	Title       string     `json:"title,omitempty"`
	Objective   string     `json:"objective,omitempty"`
	Constraints []string   `json:"constraints,omitempty"`
	Remove      []string   `json:"remove,omitempty"`
	Acceptance  []string   `json:"acceptance"`
	ReadOnly    *bool      `json:"read_only,omitempty"`
	Reason      string     `json:"reason,omitempty"`
	Approved    bool       `json:"approved,omitempty"`
	Pending     bool       `json:"pending,omitempty"`
	Select      bool       `json:"select,omitempty"`
	Steps       []Step     `json:"steps,omitempty"`
	Status      NodeStatus `json:"status,omitempty"`
	Criterion   string     `json:"criterion,omitempty"`
	Ref         string     `json:"ref,omitempty"`
}

func (t *SessionTree) Owner(id string) *TreeNode {
	for i := 0; i < len(t.Nodes); i++ {
		n := t.Nodes[id]
		if n == nil {
			return nil
		}
		if n.Type == NodeGoal {
			return n
		}
		id = n.Parent
	}
	return nil
}
func (t *SessionTree) Focus() *TreeNode { return t.Owner(t.Cursor) }
func (t *SessionTree) foldable(n *TreeNode) bool {
	if n == nil || n.Type != NodeSubtask || n.Pinned || n.ID == t.Cursor || n.Status != StatusDone && n.Status != StatusSuperseded {
		return false
	}
	if g := t.Owner(n.ID); g == nil || g.Goal == nil || g.Goal.ResumeNodeID == n.ID {
		return false
	}
	for _, id := range n.Children {
		if !t.foldable(t.Nodes[id]) {
			return false
		}
	}
	return true
}

func taskStatus(s NodeStatus) bool { return s.Valid() && s != StatusPaused && s != StatusCancelled }
func terminal(s NodeStatus) bool {
	return s == StatusDone || s == StatusCancelled || s == StatusSuperseded
}

func (t *SessionTree) usable(g *TreeNode, id string) bool {
	for i := 0; i < len(t.Nodes); i++ {
		n := t.Nodes[id]
		if n == nil || n.Promoted || terminal(n.Status) {
			return false
		}
		if n == g {
			return true
		}
		if n.Type != NodeSubtask || n.Revision != 0 && n.Revision != g.Revision {
			return false
		}
		id = n.Parent
	}
	return false
}

func (t *SessionTree) focus(g *TreeNode) error {
	if g != nil && g.Status != StatusActive {
		return ErrTransition
	}
	old := t.Focus()
	if old == g {
		return nil
	}
	if old != nil && !terminal(old.Status) {
		old.Goal.ResumeNodeID = t.Cursor
	}
	t.Cursor = ""
	if g != nil {
		t.Cursor = g.ID
		if t.usable(g, g.Goal.ResumeNodeID) {
			t.Cursor = g.Goal.ResumeNodeID
		}
		g.Goal.ResumeNodeID = ""
	}
	return nil
}

func (t *SessionTree) appendNode(parent *TreeNode, n TreeNode, now time.Time) *TreeNode {
	n.ID = generateNodeID(now)
	n.CreatedAt = now
	n.UpdatedAt = now
	if parent != nil {
		n.Parent = parent.ID
		n.Depth = parent.Depth + 1
		parent.Children = append(parent.Children, n.ID)
		parent.UpdatedAt = now
	}
	t.Nodes[n.ID] = &n
	return &n
}

func (t *SessionTree) create(c Change, src string, now time.Time) (string, error) {
	if c.Objective == "" {
		c.Objective = c.Title
	}
	spec := &GoalSpec{Objective: c.Objective, SourceRefs: []string{src}, Constraints: slices.Clone(c.Constraints), Acceptance: slices.Clone(c.Acceptance), ReadOnly: c.ReadOnly != nil && *c.ReadOnly}
	status := StatusActive
	if c.Pending {
		status = StatusPending
	}
	g := t.appendNode(t.Nodes[t.RootID], TreeNode{Type: NodeGoal, Status: status, Title: c.Title, Goal: spec, Revision: 1}, now)
	if c.Select || !c.Pending && t.Cursor == "" {
		return g.ID, t.focus(g)
	}
	return g.ID, nil
}

func (t *SessionTree) apply(c Change, src string, now time.Time) (string, error) {
	if c.Op == "create" && c.ID != "" {
		return "", ErrInvalidArgument
	}
	if c.Op == "create" {
		return t.create(c, src, now)
	}
	n := t.Nodes[c.ID]
	g := t.Owner(c.ID)
	if n == nil || g == nil {
		return "", ErrNotFound
	}
	if c.Revision != 0 && c.Revision != g.Revision {
		return "", ErrConflict
	}
	if terminal(g.Status) {
		return "", ErrTransition
	}
	if c.Op == "cursor" || c.Op == "task" {
		if g != t.Focus() || !t.usable(g, n.ID) {
			return "", ErrTransition
		}
		if c.Op == "cursor" {
			t.Cursor = n.ID
		} else {
			if n.Type != NodeSubtask || !taskStatus(c.Status) {
				return "", ErrTransition
			}
			n.Status = c.Status
			n.UpdatedAt = now
			if !t.usable(g, t.Cursor) {
				t.Cursor = g.ID
			}
		}
		return n.ID, nil
	}
	if n != g {
		return "", ErrTransition
	}
	s := g.Goal
	g.UpdatedAt = now
	switch c.Op {
	case "select":
		return g.ID, t.focus(g)
	case "activate", "unblock", "resume":
		if c.Op == "activate" && g.Status != StatusPending || c.Op == "unblock" && (g.Status != StatusBlocked || strings.TrimSpace(c.Reason) == "") || c.Op == "resume" && g.Status != StatusPaused {
			return "", ErrTransition
		}
		g.Status = StatusActive
		s.BlockReason = ""
		if c.Op == "resume" || c.Select || t.Cursor == "" {
			return g.ID, t.focus(g)
		}
	case "cancel":
		g.Status = StatusCancelled
	case "replace":
		c.Select = c.Select || g == t.Focus()
		g.Status = StatusSuperseded
		id, err := t.create(c, src, now)
		if err != nil {
			return "", err
		}
		t.Nodes[id].Supersedes = []string{g.ID}
		return id, nil
	case "refine":
		before := s.clone()
		if c.Objective != "" {
			s.Objective = c.Objective
		}
		for _, v := range c.Remove {
			idx := slices.Index(s.Constraints, v)
			if idx < 0 {
				return "", ErrTransition
			}
			s.Constraints = slices.Delete(s.Constraints, idx, idx+1)
		}
		for _, v := range c.Constraints {
			if !slices.Contains(s.Constraints, v) {
				s.Constraints = append(s.Constraints, v)
			}
		}
		if c.Acceptance != nil {
			s.Acceptance = slices.Clone(c.Acceptance)
		}
		if c.ReadOnly != nil {
			s.ReadOnly = *c.ReadOnly
		}
		if before.Objective != s.Objective || before.ReadOnly != s.ReadOnly || !slices.Equal(before.Constraints, s.Constraints) || !slices.Equal(before.Acceptance, s.Acceptance) {
			g.Revision++
			s.ResumeNodeID = ""
			s.NextAction = ""
			g.Summary = ""
			s.SourceRefs = append(s.SourceRefs, src)
			if g == t.Focus() {
				t.Cursor = g.ID
			}
		}
		if c.Select {
			return g.ID, t.focus(g)
		}
	default:
		if g.Status != StatusActive {
			return "", ErrTransition
		}
		switch c.Op {
		case "pause":
			g.Status = StatusPaused
		case "block":
			if strings.TrimSpace(c.Reason) == "" {
				return "", ErrTransition
			}
			g.Status = StatusBlocked
			s.BlockReason = c.Reason
		case "add_task":
			if t.Focus() != g || c.Revision != g.Revision {
				return "", ErrConflict
			}
			task := t.appendNode(g, TreeNode{Type: NodeSubtask, Title: c.Title, Status: StatusPending, Revision: g.Revision}, now)
			return task.ID, nil
		case "progress":
			s.NextAction = c.Reason
		case "evidence":
			if c.Revision != g.Revision || strings.TrimSpace(c.Ref) == "" || !slices.Contains(s.Acceptance, c.Criterion) {
				return "", ErrTransition
			}
			e := t.appendNode(g, TreeNode{Title: "Evidence", Type: NodeArtifactRef, Status: StatusDone, ContentRef: c.Ref, Criterion: c.Criterion, Revision: g.Revision}, now)
			g.Evidence = append(g.Evidence, e.ID)
		case "complete":
			if !c.Approved {
				if len(s.Acceptance) == 0 {
					return "", ErrTransition
				}
				for _, key := range s.Acceptance {
					if !slices.ContainsFunc(g.Evidence, func(id string) bool {
						e := t.Nodes[id]
						return e != nil && e.Parent == g.ID && e.Criterion == key && e.Revision == g.Revision && e.ContentRef != ""
					}) {
						return "", fmt.Errorf("%w: missing current evidence", ErrTransition)
					}
				}
			} else {
				s.SourceRefs = append(s.SourceRefs, src)
				s.ApprovalSource = src
			}
			g.Status = StatusDone
		case "plan":
			if c.Revision != g.Revision || len(c.Steps) == 0 || t.Focus() != g {
				return "", ErrConflict
			}
			for _, id := range g.Children {
				old := t.Nodes[id]
				if old.Metadata["kind"] == "plan_batch" && old.Status == StatusActive {
					old.Status = StatusSuperseded
					old.UpdatedAt = now
				}
			}
			plan := t.appendNode(g, TreeNode{Type: NodeSubtask, Title: c.Title, Status: StatusActive, Revision: g.Revision, Metadata: map[string]any{"kind": "plan_batch", "source": "dispatcher"}}, now)
			seen := map[string]bool{}
			for _, step := range c.Steps {
				if step.ID == "" || seen[step.ID] {
					return "", ErrInvalidArgument
				}
				seen[step.ID] = true
				t.appendNode(plan, TreeNode{Type: NodeSubtask, Title: step.Title, Summary: step.Summary, Status: StatusPending, Metadata: map[string]any{"step_id": step.ID, "agent": step.Agent}}, now)
			}
			t.Cursor = plan.ID
			return plan.ID, nil
		default:
			return "", ErrInvalidArgument
		}
	}
	if g.Status != StatusActive && g == t.Focus() {
		return g.ID, t.focus(nil)
	}
	return g.ID, nil
}

func (t *SessionTree) ValidateGoals() error {
	if len(t.Nodes) > MaxNodes {
		return ErrTreeFull
	}
	root := t.Nodes[t.RootID]
	if t.FormatVersion != GoalFormat || t.Version == 0 || root == nil || root.ID != t.RootID || root.Type != NodeSession || root.Parent != "" || root.Depth != 0 {
		return ErrManaged
	}
	seen := map[string]bool{t.RootID: true}
	queue := []*TreeNode{root}
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		if t.Nodes[n.ID] != n || validateNodeID(n.ID) != nil || strings.TrimSpace(n.Title) == "" || len(n.Title) > TitleMaxBytes || !utf8.ValidString(n.Title) || len(n.Summary) > SummaryMaxBytes {
			return ErrInvalidArgument
		}
		for _, id := range n.Children {
			child := t.Nodes[id]
			if child == nil || child.ID != id || seen[id] || child.Parent != n.ID || child.Depth != n.Depth+1 {
				return ErrInvalidArgument
			}
			seen[id] = true
			queue = append(queue, child)
			if n == root {
				s := child.Goal
				if child.Type != NodeGoal || child.Promoted || s == nil || child.Revision == 0 || strings.TrimSpace(s.Objective) == "" || !child.Status.Valid() {
					return ErrInvalidArgument
				}
				for _, list := range [][]string{s.Constraints, s.Acceptance} {
					unique := map[string]bool{}
					for _, v := range list {
						if strings.TrimSpace(v) == "" || unique[v] {
							return ErrInvalidArgument
						}
						unique[v] = true
					}
				}
			} else if child.Goal != nil || child.Type == NodeGoal || child.Type == NodeSession || !child.Type.Valid() || !taskStatus(child.Status) {
				return ErrInvalidArgument
			}
		}
	}
	if len(seen) != len(t.Nodes) {
		return ErrInvalidArgument
	}
	if t.Cursor != "" {
		g := t.Focus()
		if g == nil || g.Status != StatusActive || !t.usable(g, t.Cursor) {
			return ErrInvalidArgument
		}
	}
	return nil
}
