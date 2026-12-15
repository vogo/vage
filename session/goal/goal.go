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

// Package goal projects the durable tree without maintaining a second index.
package goal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/vogo/vage/session/tree"
)

type Item struct {
	ID       string          `json:"id"`
	Title    string          `json:"title"`
	Status   tree.NodeStatus `json:"status"`
	Revision uint64          `json:"revision"`
	Current  bool            `json:"current"`
}
type View struct {
	Version uint64 `json:"version"`
	Legacy  bool   `json:"legacy,omitempty"`
	Items   []Item `json:"goals"`
}

func Read(ctx context.Context, s tree.SessionTreeStore, id string) (*tree.SessionTree, error) {
	t, err := s.GetTree(ctx, id)
	if errors.Is(err, tree.ErrTreeMissing) {
		return &tree.SessionTree{SessionID: id}, nil
	}
	if err != nil {
		return nil, err
	}
	if t.SessionID != id || t.Nodes[t.RootID] == nil {
		return nil, tree.ErrInvalidArgument
	}
	if t.FormatVersion != 0 {
		if err = t.ValidateGoals(); err != nil {
			return nil, err
		}
	}
	return t, nil
}

func List(t *tree.SessionTree) View {
	v := View{Version: t.Version, Items: []Item{}}
	if t.RootID == "" {
		return v
	}
	ids := t.Nodes[t.RootID].Children
	if t.FormatVersion == 0 {
		v.Legacy = true
		ids = []string{t.RootID}
	}
	focus := t.Focus()
	for _, id := range ids {
		g := t.Nodes[id]
		if g != nil && g.Type == tree.NodeGoal {
			v.Items = append(v.Items, Item{g.ID, g.Title, g.Status, g.Revision, g == focus})
		}
	}
	return v
}

// WorkingSet omits terminal and outdated branches from model instructions.
func WorkingSet(t *tree.SessionTree, limit int) string {
	var b strings.Builder
	items := List(t).Items
	count := 0
	for _, current := range []bool{true, false} {
		for _, i := range items {
			if i.Current != current || i.Status == tree.StatusDone || i.Status == tree.StatusCancelled || i.Status == tree.StatusSuperseded {
				continue
			}
			data, _ := json.Marshal(i)
			if b.Len()+len(data)+64 > limit {
				count++
				continue
			}
			b.Write(data)
			b.WriteByte('\n')
		}
	}
	if count > 0 {
		if limit-b.Len() >= 40 {
			fmt.Fprintf(&b, "+%d goals (use goal_list)\n", count)
		}
	}
	if g := t.Focus(); g != nil {
		var walk func(*tree.TreeNode)
		walk = func(n *tree.TreeNode) {
			for _, id := range n.Children {
				c := t.Nodes[id]
				if c == nil || c.Type != tree.NodeSubtask || c.Promoted || c.Status == tree.StatusSuperseded || c.Revision != 0 && c.Revision != g.Revision {
					continue
				}
				line := fmt.Sprintf("task %s %s %q cursor=%t\n", id, c.Status, c.Title, id == t.Cursor)
				if b.Len()+len(line) > limit {
					return
				}
				b.WriteString(line)
				walk(c)
			}
		}
		walk(g)
	}
	return b.String()
}

type Scope struct {
	Tree     *tree.SessionTree
	Selected *tree.TreeNode
	Inspect  bool
}
type scopeKey struct{}

func WithScope(ctx context.Context, s Scope) context.Context {
	return context.WithValue(ctx, scopeKey{}, s)
}

func FromContext(ctx context.Context) (Scope, bool) {
	s, ok := ctx.Value(scopeKey{}).(Scope)
	return s, ok
}

func (s Scope) ReadOnly() bool {
	return s.Inspect || s.Selected == nil || s.Selected.Goal == nil || s.Selected.Goal.ReadOnly || s.Selected.Status != tree.StatusActive
}
