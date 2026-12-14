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

package taskagent

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"

	"github.com/vogo/largemodel/schema"
	"github.com/vogo/vage/memory"
	"github.com/vogo/vage/tool"
	memtool "github.com/vogo/vage/tool/memory"
)

// RegisterMemoryTools binds a registry to one agent's facts. Shared facts
// use the store tier. Private facts require a session ID and a session tier.
// Use separate registries for agents with different memory scopes.
func RegisterMemoryTools(reg *tool.Registry, agentID string, mgr *memory.Manager) error {
	if mgr == nil || strings.TrimSpace(agentID) == "" {
		return errors.New("taskagent: memory tools require a manager and agent ID")
	}
	return memtool.Register(reg, &memoryToolStore{mgr: mgr, agentID: agentID, root: "fact:" + base64.RawURLEncoding.EncodeToString([]byte(agentID)) + ":"})
}

type memoryToolStore struct {
	mgr           *memory.Manager
	agentID, root string
}

// Scope even custom tiers that don't implement Manager.ForSession rebinding.
// Keep tool facts separate from messages and archived session entries.
func (s *memoryToolStore) scope(ctx context.Context, key string) (memory.Memory, string, error) {
	ns, _, qualified := strings.Cut(key, ":")
	if !qualified || memtool.IsSharedNamespace(ns) {
		if s.mgr.Store() == nil {
			return nil, "", errors.New("memory tools require a store tier for shared facts")
		}
		return s.mgr.Store(), s.root + "shared:", nil
	}
	sid := schema.SessionIDFromContext(ctx)
	if strings.TrimSpace(sid) == "" || s.mgr.Session() == nil {
		return nil, "", errors.New("private facts require a session ID and session tier")
	}
	return s.mgr.ForSession(s.agentID, sid).Session(), s.root + "private:" + base64.RawURLEncoding.EncodeToString([]byte(sid)) + ":", nil
}

func (s *memoryToolStore) Get(ctx context.Context, key string) (any, error) {
	tier, root, err := s.scope(ctx, key)
	if err != nil {
		return nil, err
	}
	return tier.Get(ctx, root+key)
}

func (s *memoryToolStore) Set(ctx context.Context, key string, v any, ttl int64) error {
	tier, root, err := s.scope(ctx, key)
	if err != nil {
		return err
	}
	return tier.Set(ctx, root+key, v, ttl)
}

func (s *memoryToolStore) Delete(ctx context.Context, key string) error {
	tier, root, err := s.scope(ctx, key)
	if err != nil {
		return err
	}
	return tier.Delete(ctx, root+key)
}

func (s *memoryToolStore) List(ctx context.Context, prefix string) ([]memtool.Entry, error) {
	tier, root, err := s.scope(ctx, prefix)
	if err != nil {
		return nil, err
	}
	rows, err := tier.List(ctx, root+prefix)
	if err != nil {
		return nil, err
	}
	out := make([]memtool.Entry, 0, len(rows))
	for _, r := range rows {
		if strings.HasPrefix(r.Key, root+prefix) {
			out = append(out, memtool.Entry{Key: strings.TrimPrefix(r.Key, root), Value: r.Value})
		}
	}
	return out, nil
}
