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
	"maps"
	"sync"

	"github.com/vogo/largemodel/schema"
)

// CheckpointStore persists node results for resume and replay.
type CheckpointStore interface {
	// Save persists a node's result.
	Save(ctx context.Context, dagID, nodeID string, resp *schema.RunResponse) error
	// Load retrieves a single node's result.
	Load(ctx context.Context, dagID, nodeID string) (*schema.RunResponse, error)
	// LoadAll retrieves all saved node results for a DAG execution.
	LoadAll(ctx context.Context, dagID string) (map[string]*schema.RunResponse, error)
	// Clear removes all saved results for a DAG execution.
	Clear(ctx context.Context, dagID string) error
}

// InMemoryCheckpointStore is an in-memory implementation of CheckpointStore.
type InMemoryCheckpointStore struct {
	mu   sync.RWMutex
	data map[string]map[string]*schema.RunResponse // dagID -> nodeID -> response
}

// NewInMemoryCheckpointStore creates a new in-memory checkpoint store.
func NewInMemoryCheckpointStore() *InMemoryCheckpointStore {
	return &InMemoryCheckpointStore{
		data: make(map[string]map[string]*schema.RunResponse),
	}
}

func (s *InMemoryCheckpointStore) Save(_ context.Context, dagID, nodeID string, resp *schema.RunResponse) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data[dagID] == nil {
		s.data[dagID] = make(map[string]*schema.RunResponse)
	}
	s.data[dagID][nodeID] = resp
	return nil
}

func (s *InMemoryCheckpointStore) Load(_ context.Context, dagID, nodeID string) (*schema.RunResponse, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if nodes, ok := s.data[dagID]; ok {
		return nodes[nodeID], nil
	}
	return nil, nil
}

func (s *InMemoryCheckpointStore) LoadAll(_ context.Context, dagID string) (map[string]*schema.RunResponse, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	nodes, ok := s.data[dagID]
	if !ok {
		return nil, nil
	}
	result := make(map[string]*schema.RunResponse, len(nodes))
	maps.Copy(result, nodes)
	return result, nil
}

func (s *InMemoryCheckpointStore) Clear(_ context.Context, dagID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.data, dagID)
	return nil
}

// CheckpointInvalidator lets stores remove rolled-back commits atomically
// without rewriting unrelated successes.
type CheckpointInvalidator interface {
	Invalidate(ctx context.Context, dagID string, nodeIDs []string) error
}

func (s *InMemoryCheckpointStore) Invalidate(_ context.Context, dagID string, nodeIDs []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range nodeIDs {
		delete(s.data[dagID], id)
	}
	return nil
}

func (de *dagExecutor) restore() error {
	for _, n := range de.nodes {
		de.result.NodeStatus[n.ID] = NodePending
	}
	store := de.cfg.CheckpointStore
	if store == nil {
		return nil
	}
	de.executionID = de.req.SessionID
	if key := de.cfg.ExecutionID; key != nil {
		de.executionID = key(de.req)
		if de.executionID == "" {
			return errors.New("orchestrate: empty checkpoint execution ID")
		}
	}
	saved, err := store.LoadAll(de.ctx, de.executionID)
	if err != nil {
		return fmt.Errorf("orchestrate: failed to load checkpoints: %w", err)
	}
	for id, resp := range saved {
		if de.nodeMap[id] == nil || resp == nil {
			continue
		}
		de.result.NodeResults[id] = resp
		de.result.NodeStatus[id] = NodeDone
		for _, child := range de.downstream[id] {
			de.inDegree[child]--
		}
	}
	return nil
}

func (de *dagExecutor) saveCheckpoint(id string, resp *schema.RunResponse) {
	if store := de.cfg.CheckpointStore; store != nil {
		if err := store.Save(de.parentCtx, de.executionID, id, resp); err != nil && de.cfg.EventHandler != nil {
			de.cfg.EventHandler.OnCheckpointError(id, err)
		}
	}
}

// A stale success after rollback would make a retry silently skip work.
// Cleanup failure must be visible alongside the original execution error.
func (de *dagExecutor) invalidateCompensated() error {
	store := de.cfg.CheckpointStore
	if store == nil {
		return nil
	}
	var ids []string
	for _, n := range de.nodes {
		if de.result.NodeStatus[n.ID] == NodeCompensated {
			ids = append(ids, n.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	ctx := de.parentCtx
	if inv, ok := store.(CheckpointInvalidator); ok {
		return inv.Invalidate(ctx, de.executionID, ids)
	}
	// Legacy stores can only replace a whole execution. Preserve commits
	// that did not participate in rollback.
	saved, err := store.LoadAll(ctx, de.executionID)
	if err != nil {
		return err
	}
	if err := store.Clear(ctx, de.executionID); err != nil {
		return err
	}
	var errs []error
	for id, resp := range saved {
		if de.result.NodeStatus[id] != NodeCompensated {
			if err := store.Save(ctx, de.executionID, id, resp); err != nil {
				errs = append(errs, fmt.Errorf("restore %q: %w", id, err))
			}
		}
	}
	return errors.Join(errs...)
}
