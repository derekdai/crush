# Chat Compact — Phase 1 实现计划

> 状态: 方案实施中 | 日期: 2026-05-23
> 范围：仅实现 `internal/agent/compact.go` 纯逻辑函数 + 测试，**不触碰 DB schema**
> 后续：Phase 2 将处理 DB 变更、agent.go 集成、config 扩展

---

## 1. 设计背景

CHAT-COMPACT.md 定义了 Crush 的 Chat Session Compact 机制，用于在对话 token 数接近 context window
上限时自动压缩历史对话，保留关键上下文给 LLM 继续工作。

本 Phase 1 聚焦于核心算法（纯函数）的实现与验证，DB 集成和 agent 调用链留待 Phase 2。

---

## 2. 这次要做什么（Phase 1 范围）

### 2.1 新建文件

| 文件 | 说明 |
|------|------|
| `internal/agent/compact.go` | 核心类型定义 + 纯函数（不访问 DB，不调用 LLM） |
| `internal/agent/compact_test.go` | 单元测试（TDD 驱动） |

### 2.2 实现的函数清单

```go
// 类型定义
- CompactPhase / CompactStatus / OnCompactProgress
- CompactConfig / CompactStats / CompactSnapshot 及其子类型

// 纯函数（不触碰 DB / 不调用 LLM）
- messageTokenCount(msg message.Message) int64
- splitHistory(messages []message.Message, preserveRatio float64) (toCompact, toKeep []message.Message, stats CompactStats, err error)
- truncateToolOutputs(messages []message.Message, budget int64, lines int) []message.Message
- verifyCompact(original []message.Message, compacted []message.Message) CompactStatus
- estimateTokenCount(messages []message.Message) int64
- isCompleteTurnBoundaries(messages []message.Message) []int     // 返回完整 turn 的边界索引
```

### 2.3 不要做的事情

- 不修改 `internal/config/config.go`
- 不修改 `internal/session/session.go`
- 不修改 `internal/message/message.go`
- 不修改 `internal/db/` 下任何文件（含 .sql 迁移）
- 不修改 `internal/agent/agent.go`
- 不新建 templates（prompt 模板留待 Phase 2）

---

## 3. 详细的实现策略

### 3.1 messageTokenCount

```go
func messageTokenCount(msg message.Message) int64
```
- 用字符数估算：`tokens = chars / 4`（通用估算公式）
- 对 tool result 消息，`content + metadata` 都计入
- 对 assistant 消息，`text + reasoning + tool call input` 都计入
- 返回 `int64`

### 3.2 splitHistory

```go
func splitHistory(
    messages []message.Message,
    preserveRatio float64,
) (toCompact, toKeep []message.Message, stats CompactStats, err error)
```

算法：
1. 为每条消息调用 `messageTokenCount`，计算 `totalTokens`
2. `keepTokens = int64(float64(totalTokens) * preserveRatio)`
3. 从尾部向前扫描消息
4. 识别完整 `turn` 的边界：一个完整 `turn = 从 user 消息（role=user, 非 tool result）　到下一个 user 消息之前` 的所有消息
5. 累加 `keep` 部分的 token 数，当 `keepTokens >= budget` 且在完整 `turn` 边界时
6. 分割点 = 该 `turn` 的第一条消息（含）
7. 返回 `toCompact`（分割点前），`toKeep`（分割点后含自身）
8. `stats.HistoryTokens = totalTokens`, `stats.KeepTokens = keepTokens`, `stats.CompactTokens = historyTokens  - keep`

边界处理：
- 若 `preserveRatio <= 0` → `toCompact = messages, toKeep = nil`
- 若 `preserveRatio >= 1` → `toCompact = nil, toKeep = messages`
- 若找不到合法 `turn` 边界（消息数少），返回简单按消息数分割（保障不退化）

### 3.3 truncateToolOutputs

```go
func truncateToolOutputs(messages []message.Message, budget int64, lines int) []message.Message
```

算法：
1. 复制消息（不修改原切片）
2. 从尾部向前遍历消息
3. 对每条 `role=tool` 消息，调用 `approxTokenCount` 估算
4. 若 `remainingBudget > tokenCount` → `remainingBudget -= tokenCount`，保留完整
5. 若 `remainingBudget <= tokenCount` → 截断到 `lines` 行
6. 在截断消息前添加 `TextContent{"[Truncated to last N lines. Original: X tokens]"}`
7. 返回新切片

工具输出截断逻辑：
- 取 content 字符串，按 `\n` 分割
- 若行数 > `lines` → 只保留最后 `lines` 行
- 若 `lines <= 0` → 仅保留 "[Truncated. Original: X tokens]" 提示

### 3.4 verifyCompact

```go
func verifyCompact(original []message.Message, compacted []message.Message) CompactStatus
```

算法：
1. `originalTokens = estimateTokenCount(original)`
2. `compactedTokens = estimateTokenCount(compacted)`
3. 若 `compactedTokens > int64(float64(originalTokens)*1.1)` → `CompactFailedInflated`
4. 若 `compactedTokens == 0` → `CompactFailedEmpty`
5. 否则 → `CompactSucceeded`

### 3.5 estimateTokenCount

```go
func estimateTokenCount(messages []message.Message) int64
```
- 对每条消息调用 `messageTokenCount`
- 返回 `total`

---

## 4. 测试策略

### 4.1 测试覆盖目标

| 函数 | 必测场景 |
|------|---------|
| `approxTokenCount` | 不同长度文本、空消息、tool result 消息、reasoning 消息 |
| `splitHistory` | 合法 + 边界比例、preserveRatio 0/1、消息数少、单条消息、仅完整 turn |
3. `truncateToolOutputs` | 预算充足无需截断、预算不足截断、正好边界、截断 message 条数 |
4. `verifyCompact` | 正常压缩、膨胀(>10%)、空结果、token 为正 |
5. `estimateTokenCount` | 求和正确性、空切片 |

### 4.2 测试用例原则

- 使用 `t.Parallel()`
- 使用 `testify/require`
- 为每个场景命名清晰的表驱动测试
- 不测试 LLM 调用（Phase 2 再处理）

---

## 5. 数据结构定义

```go
package agent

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

// CompactConfig (Phase 1 仅定义结构，不接入 config 加载).
// DB / config 集成留待 Phase 2（已预先定义好，供测试使用）。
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
```

---

## 6. 文件变更清单（Phase 1）

| 文件 | 变更 | 说明 |
|------|------|------|
| `internal/agent/compact.go` | 新增 | 核心类型 + 纯函数 |
| `internal/agent/compact_test.go` | 新增 | 单元测试（TDD） |

**不改的文件（Phase 1 禁止修改）**：
- `internal/config/config.go` — config 加载留待 Phase 2
- `internal/session/session.go` — DB 加列留待 Phase 2
- `internal/message/message.go` — message 不变动
- `internal/db/*` — DB schema 留待 Phase 2
- `internal/agent/agent.go` — Run 循环集成留待 Phase 2
- `internal/agent/templates/*` — prompt 模板留待 Phase 2

---

## 7. 验收标准

1. `go test ./internal/agent/ -run TestCompact` 全部通过
2. `go build ./internal/agent/` 编译通过
3. `task lint`（或 `golangci-lint run ./internal/agent/compact*.go`）通过
4. 代码没有 magic number（除了 `1.1` 容差），所有常量用 `const` 命名

---

## 8. Phase 2 展望（后续工作）

| 议题 | Phase 2 处理 |
|------|-------------|
| DB Migration | 新增 `compaction_message_id`、`compact_snapshot` 到 `sessions`；新增 `is_compact_message` 到 `messages` |
| Session 结构 | 新增 `CompactionMessageID`、`CompactSnapshotJSON` |
| Config 加载 | 新增 `Compact` 字段到 `config.Options` |
| Agent 集成 | `sessionAgent.Run()` 加 compact 检查 + `compactDraft` / `compactReview` 调用链 |
| Prompt 模板 | `internal/agent/templates/compact.md`、 `compact_review.md` |
| DB 操作 | `mergeCompactResult` — 写摘要消息到 DB |
| TUI 进度 | 通过 pubsub callback 显示 compact 进度 |
