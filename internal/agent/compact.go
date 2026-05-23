package agent

import (
	"strings"

	"github.com/charmbracelet/crush/internal/message"
)

// CompactPhase identifies which stage of compact is executing.
type CompactPhase string

const (
	CompactPhaseSplit  CompactPhase = "split"
	CompactPhaseDraft  CompactPhase = "draft"
	CompactPhaseReview CompactPhase = "review"
	CompactPhaseMerge  CompactPhase = "merge"
)

// CompactStatus indicates the outcome of the compact operation.
type CompactStatus int

const (
	CompactSucceeded CompactStatus = iota
	CompactNoop
	CompactFailedInflated
	CompactFailedEmpty
	CompactFailedTokenCountError
	CompactFailedJSONParse
	CompactFailedReview
	CompactTruncatedOnly
	CompactCircuitBreakerOpen
)

// CompactConfig defines configuration for the compact operation.
type CompactConfig struct {
	Threshold               float64
	ForceThreshold          float64
	PreserveRatio           float64
	MinHistoryTokens        int64
	ToolOutputTokenBudget   int64
	ToolOutputTruncateLines int
	CompactModel            string
	ReviewModel             string
	MaxJSONRetries          int
	MaxConsecutiveFailures  int
	Disabled                bool
}

// DefaultCompactConfig returns the default compact configuration.
func DefaultCompactConfig() CompactConfig {
	return CompactConfig{
		Threshold:               0.5,
		ForceThreshold:          0.85,
		PreserveRatio:           0.3,
		MinHistoryTokens:        30000,
		ToolOutputTokenBudget:   50000,
		ToolOutputTruncateLines: 30,
		MaxJSONRetries:          2,
		MaxConsecutiveFailures:  3,
		Disabled:                false,
	}
}

// messageTokenCount estimates the number of tokens in a message.
// Uses a simple heuristic: 1 token ≈ 4 characters.
func messageTokenCount(msg message.Message) int64 {
	var total int64
	for _, part := range msg.Parts {
		switch p := part.(type) {
		case message.TextContent:
			total += int64(len(p.Text)) / 4
		case message.ToolResult:
			total += int64(len(p.Content)) / 4
		case message.ReasoningContent:
			total += int64(len(p.Thinking)) / 4
		case message.ToolCall:
			total += int64(len(p.Input)) / 4
		}
	}
	return total
}

// CompactStats carries per-phase statistics.
type CompactStats struct {
	HistoryTokens    int64
	KeepTokens       int64
	CompactTokens    int64
	DraftTokens      int64
	CompressionRatio float64
	IssuesFound      int
	IssuesFixed      int
	ReviewPassed     bool
	OldTotalTokens   int64
	NewTotalTokens   int64
	TokenSavings     int64
	Error            string
}

// OnCompactProgress is called at each compact phase transition.
type OnCompactProgress func(phase CompactPhase, status string, stats CompactStats)

// TODO: 以下为占位实现，将在后续 TDD 循环中实现
// ---------------------------------------------------------------------------
// estimateTokenCount, splitHistory, truncateToolOutputs, verifyCompact
// 等函数将在后续 TDD 循环中逐步添加

// estimateTokenCount estimates the total token count for a slice of messages.
func estimateTokenCount(messages []message.Message) int64 {
	var total int64
	for _, msg := range messages {
		total += messageTokenCount(msg)
	}
	return total
}

// splitHistory splits messages into two parts: those to be compacted and those to keep.
// preserveRatio (0.0-1.0) indicates the portion of recent messages to keep verbatim.
func splitHistory(messages []message.Message, preserveRatio float64) (toCompact, toKeep []message.Message, stats CompactStats, err error) {
	if preserveRatio <= 0 {
		return messages, nil, CompactStats{}, nil
	}
	if preserveRatio >= 1 {
		return nil, messages, CompactStats{}, nil
	}

	totalTokens := estimateTokenCount(messages)
	keepTokens := int64(float64(totalTokens) * preserveRatio)

	if totalTokens == 0 {
		return messages, nil, CompactStats{
			HistoryTokens: totalTokens,
			KeepTokens:    0,
			CompactTokens: 0,
		}, nil
	}

	// Find the split point by working from the end and ensuring
	// we land on a user message boundary (start of a turn).
	var accumulated int64
	splitIndex := len(messages)
	for i := len(messages) - 1; i >= 0; i-- {
		accumulated += messageTokenCount(messages[i])
		if accumulated >= keepTokens {
			// Walk forward to find a user message boundary
			for j := i; j < len(messages); j++ {
				if messages[j].Role == message.User {
					splitIndex = j
					break
				}
			}
			if splitIndex >= len(messages) {
				// No user boundary found, use simple split
				splitIndex = i
			}
			break
		}
	}

	keepTokensActual := estimateTokenCount(messages[splitIndex:])
	return messages[:splitIndex], messages[splitIndex:], CompactStats{
		HistoryTokens: totalTokens,
		KeepTokens:    keepTokensActual,
		CompactTokens: totalTokens - keepTokensActual,
	}, nil
}

// truncateToolOutputs truncates tool result messages that exceed the budget.
// From the end, tool outputs are preserved in full until budget runs out,
// then they are truncated to the last `lines` lines.
func truncateToolOutputs(messages []message.Message, budget int64, lines int) []message.Message {
	if lines <= 0 {
		lines = 30
	}

	result := make([]message.Message, len(messages))
	copy(result, messages)

	remaining := budget
	for i := len(result) - 1; i >= 0; i-- {
		msg := result[i]
		if msg.Role != message.Tool {
			continue
		}

		msgTokenCount := messageTokenCount(msg)
		if remaining >= msgTokenCount {
			remaining -= msgTokenCount
			continue
		}

		// Budget exhausted for this message
		result[i] = truncateToolMessage(msg, lines)
	}

	return result
}

// truncateToolMessage truncates tool result parts in a message to the last N lines.
func truncateToolMessage(msg message.Message, lines int) message.Message {
	truncated := msg.Clone()
	for j, part := range truncated.Parts {
		if tr, ok := part.(message.ToolResult); ok {
			textLines := strings.Split(tr.Content, "\n")
			if len(textLines) > lines && lines > 0 {
				start := len(textLines) - lines
				textLines = textLines[start:]
				tr.Content = strings.Join(textLines, "\n")
				truncated.Parts[j] = tr
			}
		}
	}
	return truncated
}

// verifyCompact checks whether the compacted history is actually smaller.
func verifyCompact(original, compacted []message.Message) CompactStatus {
	originalTokens := estimateTokenCount(original)
	compactedTokens := estimateTokenCount(compacted)

	if compactedTokens == 0 {
		return CompactFailedEmpty
	}
	if compactedTokens > int64(float64(originalTokens)*1.1) {
		return CompactFailedInflated
	}
	return CompactSucceeded
}
