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
	"fmt"

	"github.com/vogo/largemodel/schema"
)

// ConversationCompactor compresses a conversation history by summarizing
// older messages while preserving protected messages (system prompt and
// recent turn pairs).
//
// ConversationCompactor is safe for concurrent use; it holds no mutable state.
type ConversationCompactor struct {
	summarizer     Summarizer
	estimator      TokenEstimator
	protectedTurns int // number of recent user/assistant turn pairs to protect
	maxInputTokens int // max tokens for summarizer input; 0 means no limit
}

// NewConversationCompactor creates a ConversationCompactor.
// protectedTurns is the number of recent turn pairs (user + assistant) to keep verbatim.
func NewConversationCompactor(summarizer Summarizer, protectedTurns int) *ConversationCompactor {
	if protectedTurns < 0 {
		protectedTurns = 0
	}

	return &ConversationCompactor{
		summarizer:     summarizer,
		estimator:      DefaultTokenEstimator,
		protectedTurns: protectedTurns,
	}
}

// WithTokenEstimator sets a custom token estimator.
func (c *ConversationCompactor) WithTokenEstimator(est TokenEstimator) *ConversationCompactor {
	if est != nil {
		c.estimator = est
	}

	return c
}

// WithMaxInputTokens sets the maximum token count for the summarizer input.
// Oversized inputs are split into bounded batches without dropping the middle.
// This prevents the summarization call itself from exceeding the context window.
func (c *ConversationCompactor) WithMaxInputTokens(n int) *ConversationCompactor {
	c.maxInputTokens = n
	return c
}

// Summarizer returns the underlying summarizer function.
func (c *ConversationCompactor) Summarizer() Summarizer {
	return c.summarizer
}

// EstimateTokens returns the total estimated token count for a message slice.
func (c *ConversationCompactor) EstimateTokens(messages []schema.Message) int {
	total := 0
	for _, msg := range messages {
		total += c.estimator(msg)
	}

	return total
}

// Compact compresses messages by summarizing eligible (non-protected) messages.
// Returns the compressed message slice and the estimated token count of the result.
//
// Protected messages include the host prefix, recent user turns and any pending request or tool group.
//
// The summary replaces all eligible messages with a single system-role message
// carrying metadata {"compressed": true, "source_count": N, "strategy": "conversation_compact"}.
func (c *ConversationCompactor) Compact(ctx context.Context, messages []schema.Message) ([]schema.Message, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}

	if len(messages) == 0 {
		return messages, 0, nil
	}

	// Identify system prompt.
	start, end := CompactionRange(messages, c.protectedTurns)
	if start >= end {
		return messages, c.EstimateTokens(messages), nil
	}
	eligible := messages[start:end]
	summaryText, err := c.Summarize(ctx, eligible)
	if err != nil {
		return nil, 0, fmt.Errorf("compactor summarize: %w", err)
	}

	summaryMsg := schema.NewSystemMessage(schema.ProtocolOf(messages), summaryText)
	summaryMsg.Metadata = map[string]any{
		"compressed":   true,
		"source_count": len(eligible),
		"strategy":     "conversation_compact",
	}

	// Reassemble: [systemPrompt] + [summaryMsg] + [protectedTail].
	result := append([]schema.Message{}, messages[:start]...)
	result = append(result, summaryMsg)
	result = append(result, messages[end:]...)
	return result, c.EstimateTokens(result), nil
}

// CompactIfNeeded publishes a smaller history when the threshold is reached.
// Returns the (possibly compressed) messages, updated token estimate, whether compaction
// occurred, and any error.
// This is a convenience for callers (CLI, HTTP handler) to avoid duplicating the check logic.
func CompactIfNeeded(
	ctx context.Context,
	compactor *ConversationCompactor,
	messages []schema.Message,
	threshold int,
) ([]schema.Message, int, bool, error) {
	if compactor == nil {
		return messages, 0, false, nil
	}

	tokens := compactor.EstimateTokens(messages)
	if tokens < threshold {
		return messages, tokens, false, nil
	}

	compressed, newTokens, err := compactor.Compact(ctx, messages)
	if err != nil {
		return messages, tokens, false, err
	}

	if newTokens >= tokens {
		return messages, tokens, false, nil
	}
	return compressed, newTokens, true, nil
}
