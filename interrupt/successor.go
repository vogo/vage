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

package interrupt

import (
	"context"
	"errors"
	"log/slog"
)

// SuccessorFinder lets a store resolve a replacement without fetching
// every conversation in a session. Return nil, nil when there is none.
// The earliest creation time wins, breaking ties by record ID.
type SuccessorFinder interface {
	FindSuccessor(ctx context.Context, sessionID, oldID string) (*Record, error)
}

// FindSuccessor supports existing stores through their List and Get methods.
func FindSuccessor(ctx context.Context, store Store, sessionID, oldID string) (*Record, error) {
	if sessionID == "" || oldID == "" {
		return nil, ErrInvalidArgument
	}
	if finder, ok := store.(SuccessorFinder); ok {
		return finder.FindSuccessor(ctx, sessionID, oldID)
	}
	metas, err := store.List(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	var first *Record
	for _, meta := range metas {
		if meta == nil || meta.ID == oldID {
			continue
		}
		r, err := store.Get(ctx, meta.ID)
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrUnknownVersion) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if r.Supersedes == oldID && r.SessionID == sessionID {
			first = earlierSuccessor(first, r)
		}
	}
	return first, nil
}

func earlierSuccessor(first, next *Record) *Record {
	if first == nil {
		return next
	}
	slog.Error("vage: multiple interrupt successors", "supersedes", next.Supersedes, "first", first.ID, "other", next.ID)
	if next.CreatedAt.Before(first.CreatedAt) || (next.CreatedAt.Equal(first.CreatedAt) && next.ID < first.ID) {
		return next
	}
	return first
}
