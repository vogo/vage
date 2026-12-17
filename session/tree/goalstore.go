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
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/vogo/largemodel/schema"
)

// GoalStore is an optional capability of the tree backend. Lease covers a whole
// user turn; Apply holds the data lock only for the duration of the commit.
type GoalStore interface {
	SessionTreeStore
	Apply(context.Context, string, Batch) (Receipt, error)
	Lease(context.Context, string) (context.Context, func(), error)
}
type (
	leaseKey struct{}
	lease    struct {
		store  GoalStore
		sid    string
		active bool
		mu     sync.Mutex
	}
)

func acquire(ctx context.Context, s GoalStore, id string, lock func() (func(), error)) (context.Context, func(), error) {
	if err := ctx.Err(); err != nil {
		return ctx, nil, err
	}
	if err := validateSessionID(id); err != nil {
		return ctx, nil, err
	}
	if l, ok := ctx.Value(leaseKey{}).(*lease); ok && l.store == s && l.sid == id {
		l.mu.Lock()
		defer l.mu.Unlock()
		if !l.active {
			return ctx, nil, ErrBusy
		}
		return ctx, func() {}, nil
	}
	release, err := lock()
	if err != nil {
		return ctx, nil, err
	}
	l := &lease{store: s, sid: id, active: true}
	return context.WithValue(ctx, leaseKey{}, l), func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.active {
			l.active = false
			release()
		}
	}, nil
}

func (s *MapTreeStore) Lease(ctx context.Context, id string) (context.Context, func(), error) {
	return acquire(ctx, s, id, func() (func(), error) {
		if _, busy := s.leases.LoadOrStore(id, true); busy {
			return nil, ErrBusy
		}
		return func() { s.leases.Delete(id) }, nil
	})
}

func (s *FileTreeStore) Lease(ctx context.Context, id string) (context.Context, func(), error) {
	return acquire(ctx, s, id, func() (func(), error) {
		f, err := os.OpenFile(filepath.Join(s.root, ".goal-"+id+".lock"), os.O_CREATE|os.O_RDWR, filePerm)
		if err != nil {
			return nil, err
		}
		ok, err := tryLockFile(f)
		if !ok || err != nil {
			_ = f.Close()
			if err != nil {
				return nil, err
			}
			return nil, ErrBusy
		}
		return func() { _ = unlockFile(f); _ = f.Close() }, nil
	})
}

func migrate(t *SessionTree, now time.Time) error {
	root := t.Nodes[t.RootID]
	if len(t.Nodes) >= MaxNodes {
		return ErrTreeFull
	}
	if root == nil || root.Type != NodeGoal || root.Parent != "" || root.Depth != 0 {
		return ErrTransition
	}
	for _, n := range t.Nodes {
		if n == nil || n != root && n.Type == NodeGoal {
			return ErrTransition
		}
		if n.Parent != "" && t.Nodes[n.Parent] == nil {
			return ErrInvalidArgument
		}
		n.Depth++
		n.Promoted = false
		n.PromotedAt = time.Time{}
	}
	r := t.appendNode(nil, TreeNode{Title: "Session", Type: NodeSession}, now)
	t.RootID = r.ID
	r.Children = []string{root.ID}
	root.Parent = r.ID
	if t.Cursor != "" && t.Nodes[t.Cursor] == nil {
		return ErrInvalidArgument
	}
	root.Goal = &GoalSpec{Objective: root.Title, SourceRefs: []string{"legacy"}, ReadOnly: true}
	root.Revision = 1
	if root.Status != StatusActive && !terminal(root.Status) {
		root.Goal.ResumeNodeID = t.Cursor
	}
	if root.Status == StatusActive {
		if !t.usable(root, t.Cursor) {
			t.Cursor = root.ID
		}
	} else {
		t.Cursor = ""
	}
	return nil
}

func (r Receipt) clone() Receipt { r.IDs = append([]string(nil), r.IDs...); return r }

// GoalPreview evaluates ordinary goal changes on an isolated working tree.
// Generated IDs are provisional. Only Apply verifies the transaction envelope,
// checks the final tree and persists a receipt. Discard a failed preview.
type GoalPreview struct {
	tree                *SessionTree
	source, lastCreated string
	now                 time.Time
}

// PreviewGoals accepts a managed snapshot or an empty session.
func PreviewGoals(old *SessionTree) (*GoalPreview, error) {
	if old == nil {
		return nil, ErrInvalidArgument
	}
	id := old.SessionID
	if old.RootID == "" {
		if len(old.Nodes) != 0 || old.Version != 0 {
			return nil, ErrInvalidArgument
		}
		old = nil
	} else if err := old.ValidateGoals(); err != nil {
		return nil, err
	}
	now := time.Now()
	return &GoalPreview{tree: beginGoals(old, id, now), source: "preview", now: now}, nil
}

func beginGoals(old *SessionTree, id string, now time.Time) *SessionTree {
	t := cloneTree(old)
	if t == nil {
		t = &SessionTree{Nodes: map[string]*TreeNode{}, SessionID: id}
		t.RootID = t.appendNode(nil, TreeNode{Type: NodeSession, Title: "Session"}, now).ID
	}
	t.FormatVersion = GoalFormat
	t.Version++
	t.UpdatedAt = now

	return t
}

// View is borrowed for read-only use until the next Step.
func (p *GoalPreview) View() *SessionTree { return p.tree }

// Step uses the same cursor, revision and event rules as an atomic batch.
func (p *GoalPreview) Step(c Change) (string, error) {
	t := p.tree
	if t == nil {
		return "", ErrInvalidArgument
	}
	if c.ID == "$new" {
		c.ID = p.lastCreated
	}
	previous := t.Focus()
	var revision uint64
	if n := t.Nodes[c.ID]; n != nil {
		revision = n.Revision
	}
	id, err := t.apply(c, p.source, p.now)
	if err != nil {
		return "", err
	}
	switch c.Op {
	case "pause", "block", "cancel", "replace", "complete":
		t.LastCompactionEventVersion = t.Version
	case "refine":
		if t.Nodes[c.ID].Revision != revision {
			t.LastCompactionEventVersion = t.Version
		}
	}
	if next := t.Focus(); next != nil && previous != next && (previous != nil || c.Op == "resume") {
		t.LastCompactionEventVersion = t.Version
	}

	if c.Op == "create" || c.Op == "replace" {
		p.lastCreated = id
	}
	if len(t.Nodes) > MaxNodes {
		return "", ErrTreeFull
	}
	return id, nil
}

func prepare(old *SessionTree, id string, b Batch, now time.Time) (*SessionTree, Receipt, error) {
	var zero Receipt
	if strings.TrimSpace(b.RequestID) == "" || len(b.RequestID) > 128 || len(b.Changes) == 0 || len(b.Changes) > MaxNodes {
		return nil, zero, ErrInvalidArgument
	}
	data, err := json.Marshal(b.Changes)
	if err != nil || len(data) > 1<<20 {
		return nil, zero, ErrInvalidArgument
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	upgrade := b.Changes[0].Op == "upgrade"
	if old != nil {
		if old.SessionID != id {
			return nil, zero, ErrInvalidArgument
		}
		if old.FormatVersion != 0 {
			if err := old.ValidateGoals(); err != nil {
				return nil, zero, err
			}
		}
		if r, ok := old.Receipts[b.RequestID]; ok {
			if r.Digest != digest {
				return nil, zero, ErrConflict
			}
			return nil, r.clone(), nil
		}
		if old.Version != b.Expected {
			return nil, zero, ErrConflict
		}
		if len(old.Receipts) >= 16384 {
			return nil, zero, ErrTreeFull
		}
		if (old.FormatVersion == 0) != upgrade {
			return nil, zero, ErrManaged
		}
	} else if b.Expected != 0 || upgrade {
		return nil, zero, ErrConflict
	}
	t := beginGoals(old, id, now)
	if t.Receipts == nil {
		t.Receipts = map[string]Receipt{}
	}
	r := Receipt{Digest: digest, Version: t.Version}
	if upgrade {
		if len(b.Changes) != 1 {
			return nil, zero, ErrTransition
		}
		if err := migrate(t, now); err != nil {
			return nil, zero, err
		}
		r.ID = t.Nodes[t.RootID].Children[0]
		r.IDs = []string{r.ID}
	} else {
		steps := GoalPreview{tree: t, source: b.RequestID, now: now}
		for _, c := range b.Changes {
			r.ID, err = steps.Step(c)
			if err != nil {
				return nil, zero, err
			}
			r.IDs = append(r.IDs, r.ID)
		}
	}
	if err := t.ValidateGoals(); err != nil {
		return nil, zero, err
	}
	t.Receipts[b.RequestID] = r.clone()
	return t, r, nil
}

func (s *MapTreeStore) Apply(ctx context.Context, id string, b Batch) (Receipt, error) {
	ctx, release, err := s.Lease(ctx, id)
	if err != nil {
		return Receipt{}, err
	}
	defer release()
	s.mu.Lock()
	t, r, err := prepare(s.trees[id], id, b, s.now())
	if t != nil {
		s.trees[id] = t
	}
	var node *TreeNode
	var count int
	if t != nil {
		node = cloneNode(t.Nodes[r.ID])
		count = len(t.Nodes)
	}
	s.mu.Unlock()
	if t != nil {
		s.dispatch(ctx, id, schema.SessionTreeOpUpdate, node, count)
		s.maybeTriggerPromotion(id, node.Parent)
	}
	return r, err
}

func (s *FileTreeStore) Apply(ctx context.Context, id string, b Batch) (Receipt, error) {
	ctx, release, err := s.Lease(ctx, id)
	if err != nil {
		return Receipt{}, err
	}
	defer release()
	mu := s.lockFor(id)
	mu.Lock()
	old, err := s.readTree(id)
	if err != nil && !errors.Is(err, ErrTreeMissing) {
		mu.Unlock()
		return Receipt{}, err
	}
	t, r, err := prepare(old, id, b, s.now())
	if t != nil && old != nil && old.FormatVersion == 0 {
		var data []byte
		data, err = json.Marshal(old)
		if err == nil {
			err = writeFileAtomic(s.treePath(id)+".legacy", data)
		}
	}
	if t != nil && err == nil {
		err = s.writeTree(id, t)
	}
	mu.Unlock()
	if err != nil {
		return Receipt{}, err
	}
	if t != nil {
		s.dispatch(ctx, id, schema.SessionTreeOpUpdate, t.Nodes[r.ID], len(t.Nodes))
		s.maybeTriggerPromotion(id, t.Nodes[r.ID].Parent)
	}
	return r, nil
}
