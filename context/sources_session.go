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
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/vogo/largemodel/schema"
	"github.com/vogo/vage/memory"
)

// DefaultSessionMemoryPrefix is the key prefix SessionMemorySource scans by
// default. It matches taskagent's historical convention so the source is a
// drop-in replacement for the previous loadAndCompressSessionHistory path.
const DefaultSessionMemoryPrefix = "msg:"

// SessionMemorySource loads ordered messages from a
// memory.Manager.ForSession view (the conversation-scoped tier), optionally
// applies the manager's compressor, and emits the resulting message slice.
//
// FetchReport.OriginalCount is filled with the pre-compression count, which
// TaskAgent uses as the index offset for newly stored messages.
type SessionMemorySource struct {
	Manager *memory.Manager
	// Prefix overrides DefaultSessionMemoryPrefix. Empty means "use default".
	Prefix string
}

// Compile-time interface conformance.
var _ Source = (*SessionMemorySource)(nil)

// Name returns SourceNameSessionMemory.
func (s *SessionMemorySource) Name() string { return SourceNameSessionMemory }

// Fetch loads, sorts, and compresses session-tier messages. List failures
// and compressor failures are both fail-open: a slog.Warn is emitted, the
// report is annotated, and the source returns whatever messages it could
// recover (possibly none). Missing Manager/session-tier or an empty
// SessionID skip without touching the Store.
func (s *SessionMemorySource) Fetch(ctx context.Context, in FetchInput) (FetchResult, error) {
	rep := schema.ContextSourceReport{Source: SourceNameSessionMemory}

	if _, managed := ctx.Value(handoffKey{}).(handoff); managed {
		rep.Status = StatusSkipped
		rep.Note = "request owns goal history"
		return FetchResult{Report: rep}, nil
	}
	if s.Manager == nil || s.Manager.Session() == nil {
		rep.Status = StatusSkipped
		rep.Note = "no session memory"
		return FetchResult{Report: rep}, nil
	}
	if in.SessionID == "" {
		rep.Status = StatusSkipped
		rep.Note = "no session"
		return FetchResult{Report: rep}, nil
	}

	view := s.Manager.ForSession(in.AgentID, in.SessionID)

	prefix := s.Prefix
	if prefix == "" {
		prefix = DefaultSessionMemoryPrefix
	}

	loaded, err := loadOrderedSession(ctx, view.Session(), prefix)
	if err != nil {
		// Fail-open: warn, mark report, return empty.
		slog.Warn("vctx: load session messages", "error", err)
		rep.Status = StatusError
		rep.Error = err.Error()
		return FetchResult{Report: rep}, nil
	}

	originalCount := len(loaded)
	rep.OriginalCount = originalCount
	rep.InputN = originalCount

	if originalCount == 0 {
		rep.Status = StatusSkipped
		return FetchResult{Report: rep}, nil
	}

	budget := in.ContextBudget
	if budget.ModelContextTokens == 0 && in.Budget > 0 {
		budget = memory.Budget{ModelContextTokens: in.Budget, AvailableHistory: in.Budget}
	}

	if c := view.Compressor(); c != nil {
		if budget.BoundedZeroHistory() {
			loaded = nil
		} else {
			compressed, compErr := memory.CompressWithBudget(ctx, c, memory.CompressionInput{
				Messages: loaded,
				Budget:   budget,
			})
			if compErr != nil {
				slog.Warn("vctx: compress session messages", "error", compErr)
				// Fall through with the uncompressed slice; do not flip Status
				// to error because we still produced output.
				rep.Note = "compressor failed; uncompressed"
			} else {
				loaded = compressed
			}
		}
	}

	out := loaded

	if len(out) < originalCount {
		rep.DroppedN = originalCount - len(out)
	}
	rep.OutputN = len(out)
	switch {
	case len(out) == 0:
		rep.Status = StatusTruncated
		if rep.Note == "" {
			if budget.BoundedZeroHistory() {
				rep.Note = "no history budget"
			} else {
				rep.Note = "compressed to empty"
			}
		}
	case rep.DroppedN > 0:
		rep.Status = StatusTruncated
	default:
		rep.Status = StatusOK
	}
	// Tokens left at zero — Builder fills via estimator.

	return FetchResult{Messages: out, Report: rep}, nil
}

// loadOrderedSession fetches every entry under prefix, sorts by key, and
// converts to schema.Message. Entries whose value is not a schema.Message
// are skipped with a slog.Warn (matching prior taskagent behaviour). The
// caller is responsible for treating any error as fail-open.
func loadOrderedSession(ctx context.Context, sess memory.Memory, prefix string) ([]schema.Message, error) {
	entries, err := sess.List(ctx, prefix)
	if err != nil {
		return nil, fmt.Errorf("vctx: list session: %w", err)
	}

	if len(entries) == 0 {
		return nil, nil
	}

	slices.SortFunc(entries, func(a, b memory.Entry) int {
		return strings.Compare(a.Key, b.Key)
	})

	msgs := make([]schema.Message, 0, len(entries))
	for _, e := range entries {
		msg, ok := e.Value.(schema.Message)
		if !ok {
			slog.Warn("vctx: unexpected entry type in session",
				"key", e.Key, "type", fmt.Sprintf("%T", e.Value))
			continue
		}
		msgs = append(msgs, msg)
	}

	return msgs, nil
}
