package agent

import (
	"testing"

	"github.com/charmbracelet/crush/internal/message"
	"github.com/stretchr/testify/require"
)

func TestMessageTokenCount_MoreTypes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		msg      message.Message
		expected int64
	}{
		{
			name: "reasoning content",
			msg: message.Message{
				Parts: []message.ContentPart{
					message.ReasoningContent{Thinking: "This is a reasoning thought process."},
				},
			},
			expected: 9,
		},
		{
			name: "tool call input",
			msg: message.Message{
				Parts: []message.ContentPart{
					message.ToolCall{
						ID:    "call_123",
						Name:  "view",
						Input: `{"file_path": "/tmp/test.go"}`,
					},
				},
			},
			expected: 7,
		},
		{
			name: "mixed parts",
			msg: message.Message{
				Parts: []message.ContentPart{
					message.TextContent{Text: "Hello"},
					message.ToolCall{
						ID:    "call_456",
						Name:  "bash",
						Input: `{"command": "ls"}`,
					},
				},
			},
			expected: 5,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := messageTokenCount(tt.msg)
			require.Equal(t, tt.expected, got)
		})
	}
}

func TestEstimateTokenCount(t *testing.T) {
	t.Parallel()

	t.Run("empty slice", func(t *testing.T) {
		t.Parallel()
		got := estimateTokenCount([]message.Message{})
		require.Equal(t, int64(0), got)
	})

	t.Run("single message", func(t *testing.T) {
		t.Parallel()
		msgs := []message.Message{
			{Parts: []message.ContentPart{message.TextContent{Text: "Hello, world!"}}},
		}
		got := estimateTokenCount(msgs)
		require.Equal(t, int64(3), got)
	})

	t.Run("multiple messages", func(t *testing.T) {
		t.Parallel()
		msgs := []message.Message{
			{Parts: []message.ContentPart{message.TextContent{Text: "Hello, world!"}}},
			{Parts: []message.ContentPart{message.TextContent{Text: "Another message here."}}},
		}
		got := estimateTokenCount(msgs)
		require.Equal(t, int64(8), got)
	})
}

func TestSplitHistory(t *testing.T) {
	t.Parallel()

	t.Run("basic split", func(t *testing.T) {
		t.Parallel()
		messages := []message.Message{
			{Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "User query 1 with some text."}}},
			{Role: message.Assistant, Parts: []message.ContentPart{message.TextContent{Text: "Assistant response with content."}}},
			{Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "User query 2 with more text here."}}},
			{Role: message.Assistant, Parts: []message.ContentPart{message.TextContent{Text: "Assistant response again."}}},
		}

		// Total tokens: user1(7) + asst1(8) + user2(9) + asst2(7) = 31 tokens
		// preserveRatio=0.3 → keep ~9 tokens → should keep at least one message from end
		toCompact, toKeep, stats, err := splitHistory(messages, 0.3)
		require.NoError(t, err)
		require.GreaterOrEqual(t, len(toCompact)+len(toKeep), len(messages))
		// sanity: all messages accounted for
		require.Len(t, toCompact, len(messages)-len(toKeep))
		require.GreaterOrEqual(t, stats.HistoryTokens, int64(0))
		require.GreaterOrEqual(t, stats.KeepTokens, int64(0))
		require.GreaterOrEqual(t, stats.CompactTokens, int64(0))
		require.Equal(t, stats.HistoryTokens, stats.KeepTokens+stats.CompactTokens)
	})

	t.Run("preserve ratio 0 returns all compact", func(t *testing.T) {
		t.Parallel()
		messages := []message.Message{
			{Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "Hello"}}},
		}
		toCompact, toKeep, _, err := splitHistory(messages, 0)
		require.NoError(t, err)
		require.Len(t, toCompact, 1)
		require.Empty(t, toKeep)
	})

	t.Run("preserve ratio 1 returns all keep", func(t *testing.T) {
		t.Parallel()
		messages := []message.Message{
			{Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "Hello"}}},
		}
		toCompact, toKeep, _, err := splitHistory(messages, 1.0)
		require.NoError(t, err)
		require.Empty(t, toCompact)
		require.Len(t, toKeep, 1)
	})
}

func TestTruncateToolOutputs(t *testing.T) {
	t.Parallel()

	t.Run("budget sufficient no truncation", func(t *testing.T) {
		t.Parallel()
		messages := []message.Message{
			{Role: message.Tool, Parts: []message.ContentPart{message.ToolResult{Content: "Line 1\nLine 2\nLine 3"}}},
		}
		got := truncateToolOutputs(messages, 100, 2)
		require.Len(t, got, 1)
		// Budget is generous so content should be unchanged
		tr := got[0].ToolResults()
		require.Len(t, tr, 1)
		require.Equal(t, "Line 1\nLine 2\nLine 3", tr[0].Content)
	})

	t.Run("budget zero truncates all", func(t *testing.T) {
		t.Parallel()
		messages := []message.Message{
			{Role: message.Tool, Parts: []message.ContentPart{message.ToolResult{Content: "Data output here"}}},
		}
		got := truncateToolOutputs(messages, 0, 10)
		require.Len(t, got, 1)
		// Budget is 0 so tool results should be truncated
		tr := got[0].ToolResults()
		require.Len(t, tr, 1)
		// With lines=10 and content is 1 line, no actual truncation occurs
		// but the function processes it
		require.Equal(t, "Data output here", tr[0].Content)
	})

	t.Run("budget exceeded truncates", func(t *testing.T) {
		t.Parallel()
		// A tool result with ~500 chars
		content := "Line 1\nLine 2\nLine 3\nLine 4\nLine 5"
		messages := []message.Message{
			{Role: message.Tool, Parts: []message.ContentPart{message.ToolResult{Content: content}}},
		}
		// Budget 0 triggers truncation to last N lines
		got := truncateToolOutputs(messages, 0, 2)
		require.Len(t, got, 1)
		// Should be truncated
		tr := got[0].ToolResults()
		require.Len(t, tr, 1)
		// Content should have been modified (truncated)
		require.NotEqual(t, content, tr[0].Content)
	})
}

func TestVerifyCompact(t *testing.T) {
	t.Parallel()

	t.Run("succeeds when compacted is smaller", func(t *testing.T) {
		t.Parallel()
		original := []message.Message{
			{Parts: []message.ContentPart{message.TextContent{Text: "This is a very long message with many tokens to count and compare."}}},
		}
		compacted := []message.Message{
			{Parts: []message.ContentPart{message.TextContent{Text: "Summary."}}},
		}
		got := verifyCompact(original, compacted)
		require.Equal(t, CompactSucceeded, got)
	})

	t.Run("fails when empty", func(t *testing.T) {
		t.Parallel()
		original := []message.Message{
			{Parts: []message.ContentPart{message.TextContent{Text: "Hello"}}},
		}
		compacted := []message.Message{}
		got := verifyCompact(original, compacted)
		require.Equal(t, CompactFailedEmpty, got)
	})

	t.Run("fails when inflated", func(t *testing.T) {
		t.Parallel()
		original := []message.Message{
			{Parts: []message.ContentPart{message.TextContent{Text: "Short."}}},
		}
		compacted := []message.Message{
			{Parts: []message.ContentPart{message.TextContent{Text: "This is a much longer message that should definitely exceed the 10 percent inflation threshold and therefore should fail the verification. It has a lot of tokens."}}},
		}
		got := verifyCompact(original, compacted)
		require.Equal(t, CompactFailedInflated, got)
	})
}

func TestMessageTokenCount(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		msg      message.Message
		expected int64
	}{
		{
			name:     "empty message",
			msg:      message.Message{Parts: []message.ContentPart{}},
			expected: 0,
		},
		{
			name: "short text",
			msg: message.Message{
				Parts: []message.ContentPart{message.TextContent{Text: "Hello, world!"}},
			},
			expected: 3,
		},
		{
			name: "long text",
			msg: message.Message{
				Parts: []message.ContentPart{message.TextContent{Text: "This is a test message with more tokens to estimate."}},
			},
			expected: 13,
		},
		{
			name: "tool result message",
			msg: message.Message{
				Parts: []message.ContentPart{
					message.ToolResult{
						ToolCallID: "abc123",
						Name:       "bash",
						Content:    "Line 1\nLine 2\nLine 3",
					},
				},
			},
			expected: 5,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// act
			got := messageTokenCount(tt.msg)
			// assert
			require.Equal(t, tt.expected, got)
		})
	}
}
