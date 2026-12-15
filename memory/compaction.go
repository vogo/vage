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

package memory

import (
	"context"
	"errors"
	"math/big"
	"strconv"
	"strings"

	"github.com/vogo/largemodel/schema"
)

// CompactionPolicy keeps the event gate independent from overflow handling.
type CompactionPolicy struct{ Normal, Early, Delta int }

func scaled(n int, ratio float64, ceil bool) int {
	r, ok := new(big.Rat).SetString(strconv.FormatFloat(ratio, 'f', -1, 64))
	if !ok || n <= 0 || ratio <= 0 {
		return 0
	}
	r.Mul(r, big.NewRat(int64(n), 1))
	q, rem := new(big.Int).QuoRem(r.Num(), r.Denom(), new(big.Int))
	if ceil && rem.Sign() != 0 {
		q.Add(q, big.NewInt(1))
	}
	return int(q.Int64())
}

// NewCompactionPolicy reserves 10% of the window for non-history input.
func NewCompactionPolicy(window int, normal, early, delta float64) CompactionPolicy {
	t := scaled(window*9, normal, false) / 10
	return CompactionPolicy{t, scaled(t, early, true), scaled(t, delta, true)}
}

func (p CompactionPolicy) Reason(history, delta int, event bool) string {
	switch {
	case history >= p.Normal && history > 0:
		return "normal"
	case event && p.Early > 0 && history >= p.Early && delta >= p.Delta:
		return "goal_event"
	default:
		return ""
	}
}

// CompactionRange returns a half-open range. A pending user request or
// unmatched parallel tool call pins its entire turn.
func CompactionRange(ms []schema.Message, keep int) (int, int) {
	start := 0
	for start < len(ms) && ms[start].Role() == schema.RoleSystem && ms[start].Metadata["compressed"] != true {
		start++
	}
	end := len(ms)
	var turns []int
	open := map[string]int{}
	for i := start; i < len(ms); i++ {
		m := ms[i]
		if m.Role() == schema.RoleUser {
			turns = append(turns, i)
		}
		for _, call := range m.ToolCalls() {
			pos := i
			if len(turns) > 0 {
				pos = turns[len(turns)-1]
			}
			open[call.ID] = pos
		}
		if m.Role() == schema.RoleTool {
			delete(open, m.ToolCallID())
		}
	}
	for _, i := range open {
		end = min(end, i)
	}
	if len(turns) > 0 && turns[len(turns)-1] == len(ms)-1 {
		end = min(end, len(ms)-1)
		turns = turns[:len(turns)-1]
	}
	if keep > 0 && len(turns) > 0 {
		end = min(end, turns[max(0, len(turns)-keep)])
	}
	return start, end
}

// Summarize processes bounded batches in source order. Partial summaries
// are never published after a failed batch.
func (c *ConversationCompactor) Summarize(ctx context.Context, ms []schema.Message) (string, error) {
	if c.summarizer == nil {
		return "", errors.New("missing summarizer")
	}
	var batch []schema.Message
	var outputs []string
	used := 0
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(outputs) >= 128 {
			return errors.New("compaction batch limit exceeded")
		}
		text, err := c.summarizer(ctx, batch)
		if err != nil {
			return err
		}
		if strings.TrimSpace(text) == "" {
			return errors.New("empty summary")
		}
		outputs = append(outputs, text)
		batch = nil
		used = 0
		return ctx.Err()
	}
	limit := c.maxInputTokens
	for _, m := range ms {
		n := c.estimator(m)
		if limit > 0 && used+n > limit {
			if err := flush(); err != nil {
				return "", err
			}
		}
		if limit <= 0 || n <= limit {
			batch = append(batch, m)
			used += n
			continue
		}
		// Split only plain material for the summarizer, never mutate replay messages.
		if len(m.ToolCalls()) > 0 || len(m.Parts()) != 1 || m.Text() == "" {
			return "", errors.New("indivisible message exceeds compaction budget")
		}
		text := []rune(m.Text())
		for len(text) > 0 {
			lo, hi := 0, min(len(text), max(1, 4*limit))
			for lo < hi {
				mid := (lo + hi + 1) / 2
				part := schema.NewTextMessage(m.Protocol(), schema.RoleUser, string(text[:mid]))
				if c.estimator(part) <= limit {
					lo = mid
				} else {
					hi = mid - 1
				}
			}
			if lo == 0 {
				return "", errors.New("fragment exceeds compaction budget")
			}
			batch = []schema.Message{schema.NewTextMessage(m.Protocol(), schema.RoleUser, string(text[:lo]))}
			if err := flush(); err != nil {
				return "", err
			}
			text = text[lo:]
		}
	}
	if err := flush(); err != nil {
		return "", err
	}
	return strings.Join(outputs, "\n"), nil
}
