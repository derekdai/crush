# Chat Compact — Phase 2 实现计划

> 状态: 方案规划 | 日期: 2026-05-23
> 范围：DB Schema 变更 + Config + Agent 集成 + Prompt 模板
> 前置：Phase 1 已完成（`internal/agent/compact.go` 核心纯函数 + 测试）
> 范围外：TUI 进度显示（Phase 3）、手动 compact 命令（v2）、背景 compact

---

## 1. Phase 2 目标

将 Phase 1 的纯函数算法接入 Crush 现有体系：
1. 新增 DB 列以持久化 compact 状态
2. 新增 Config 字段让用户可配置 compact 参数
3. 在 `sessionAgent.Run()` 中集成 compact 检查与触发
4. 实现 `compactDraft` / `compactReview`（调用 LLM）
5. 实现 `mergeCompactResult`（DB 操作）

---

## 2. 本次的变更清单

| 文件 | 变更类型 | 说明 |
|------|---------|------|
| `internal/db/migrations/2026..._add_compact_to_sessions.sql` | 新建 | Migration：sessions 表新增列 |
| `internal/db/migrations/2026..._add_is_compact_to_messages.sql` | 新建 | Migration：messages 表新增列 |
| `internal/db/sql/sessions.sql` | 修改 | 更新查询以包含新列 |
| `internal/db/sql/messages.sql` | 修改 | 更新查询以包含新列 |
| `internal/db/models.go` | 重新生成 | sqlc 生成（含新字段） |
| `internal/session/session.go` | 修改 | Session 结构新增字段 |
| `internal/session/session.go` | 修改 | fromDBItem / Save / Update 适配新字段 |
| `internal/config/config.go` | 修改 | Options 新增 `Compact` 字段 |
| `internal/config/config.go` | 修改 | 默认值处理 |
| `internal/agent/agent.go` | 修改 | Run() 集成 compact 检查 |
| `internal/agent/agent.go` | 修改 | StopWhen 改用 compact 阈值 |
| `internal/agent/agent.go` | 修改 | getSessionMessages 适配 CompactionMessageID |
| `internal/agent/compact.go` | 新增 | compactDraft + compactReview（调用 LLM） |
| `internal/agent/templates/compact.md` | 新建 | Compact system prompt |
| `internal/agent/templates/compact_review.md` | 新建 | Review prompt |
| `internal/agent/compact_test.go` | 新增 | Phase 2 相关测试 |

**Phase 2 不改的文件**：
- `internal/agent/coordinator.go` — 保持零改动（auto compact 不走 Coordinator）
- `internal/agent/notify/notify.go` — 不扩展 notify 职责（用 callback 模式）
- `internal/ui/` — 进度显示放 Phase 3
- `internal/workspace/` — 不暴露到 workspace 层

---

## 3. 详细方案

### 3.1 DB Schema 变更

#### Sessions 表新增字段

```sql
ALTER TABLE sessions ADD COLUMN compaction_message_id TEXT DEFAULT NULL;
ALTER TABLE sessions ADD COLUMN compact_snapshot TEXT DEFAULT NULL;
```

- `compaction_message_id`: 指向 compact 摘要消息（类似 summary_message_id）
- `compact_snapshot`: 存储 JSON 格式的 CompactSnapshot（可选，用于增量合并）

#### Messages 表新增字段

```sql
ALTER TABLE messages ADD COLUMN is_compact_message INTEGER DEFAULT 0;
```

- `is_compact_message`: 标记该消息是否为 compact 产生的摘要消息

#### sqlc 重新生成

运行 `sqlc generate`（或等价的 make target）以生成新的 `internal/db/models.go`。新增字段会自动添加到生成的 Go 结构中。

### 3.2 Session 结构变更

```go
// internal/session/session.go

type Session struct {
    ID                    string
    ParentSessionID       string
    Title                 string
    MessageCount          int64
    PromptTokens          int64
    CompletionTokens      int64
    EstimatedUsage        bool
    SummaryMessageID      string   // 保留：现有 summarize 机制
    CompactionMessageID   string   // 新增：compact 摘要消息 ID
    CompactSnapshotJSON   string   // 新增：用于增量合并
    Cost                  float64
    Todos                 []Todo
    CreatedAt             int64
    UpdatedAt             int64
}
```

需要修改 `fromDBItem` 和 `Save` 方法以读写新字段。

### 3.3 Config 变更

```go
// internal/config/config.go

type Options struct {
    // ... 现有字段 ...
    DisableAutoSummarize bool           `json:"disable_auto_summarize,omitempty"`
    Compact              *CompactConfig `json:"compact,omitempty"`  // 新增
    // ...
}
```

`CompactConfig` 结构已在 Phase 1 定义于 `internal/agent/compact.go`：

```go
// Threshold: 默认 0.5
// ForceThreshold: 默认 0.85
// PreserveRatio: 默认 0.3
// MinHistoryTokens: 默认 30000
// ToolOutputTokenBudget: 默认 50000
// ToolOutputTruncateLines: 默认 30
// CompactModel: 默认 ""（用主模型）
// ReviewModel: 默认 ""（用主模型）
// MaxJSONRetries: 默认 2
// MaxConsecutiveFailures: 默认 3
// Disabled: 默认 false
```

### 3.4 Agent Run 集成

#### 3.4.1 新 StopWhen 条件

现有的 `StopWhen` 条件（在 `agent.go:461-486`）：
```go
StopWhen: []fantasy.StopCondition{
    func(_ []fantasy.StepResult) bool {
        // 基于 remaining tokens 判断是否 summarize
    },
    func(steps []fantasy.StepResult) bool {
        return hasRepeatedToolCalls(...)
    },
}
```

改为：
1. **保留现有的循环检测**（第 2 个 condition）
2. **替换第 1 个 condition**：从 `summarize` 触发改为 `compact` 触发
   - 计算 `(PromptTokens + CompletionTokens) / ContextWindow`
   - 若 >= `Threshold` 且不在安全点 → 推迟
   - 若 >= `ForceThreshold` → 强力触发（忽略失败限制）
   - 若 `Compact.Disabled` → 跳过

#### 3.4.2 安全点检查

在 `Run` 的每个 step 后调用 `checkCompactNeed`：

```go
func (a *sessionAgent) checkCompactNeed(session session.Session, stepResults []fantasy.StepResult) (shouldCompact bool) {
    if a.compactConfig.Disabled {
        return false
    }
    cw := a.largeModel.Get().CatwalkCfg.ContextWindow
    if cw == 0 {
        return false
    }
    tokens := session.CompletionTokens + session.PromptTokens
    ratio := float64(tokens) / float64(cw)
    if ratio < a.compactConfig.Threshold {
        return false
    }
    // 检查是否在安全点（无未完成的 tool calls）
    // 若不在安全点 → 推迟到下个 step
    return a.isAtSafePoint(stepResults)
}
```

#### 3.4.3 compact 执行流程

```go
func (a *sessionAgent) compactSession(ctx context.Context, sessionID string) error {
    // 1. splitHistory
    // 2. truncateToolOutputs
    // 3. compactDraft (LLM call)
    // 4. compactReview (LLM call)
    // 5. verifyCompact
    // 6. mergeCompactResult (DB write)
}
```

### 3.5 compactDraft / compactReview（LLM 调用）

```go
// compactDraft 调用 compactModel 生成 draft snapshot
func compactDraft(ctx context.Context, history []message.Message, priorSnapshot *CompactSnapshot, model Agent) (*CompactSnapshot, error)

// compactReview 调用 reviewModel 交叉审查
func compactReview(ctx context.Context, history []message.Message, draft CompactSnapshot, model Agent) (*CompactSnapshot, error)
```

这些函数需要：
- 构建 `fantasy.Agent`（使用 compact/review model）
- 调用 `fantasy.Agent.Stream()`
- 解析 JSON 响应
- JSON 失败时重试（最多 `MaxJSONRetries` 次）

### 3.6 mergeCompactResult（DB 操作）

```go
func (a *sessionAgent) mergeCompactResult(ctx context.Context, sessionID string, snapshot CompactSnapshot, historyToKeep []message.Message) error {
    // 1. 将 snapshot 序列化为消息（user + assistant 对）
    // 2. 标记为 compact 消息 (is_compact_message=1)
    // 3. 创建到 messages 表
    // 4. 更新 session.compaction_message_id
    // 5. 重置 token counters
    return nil
}
```

---

## 4. 执行顺序

```
1. DB Migration（新增列）
   ↓
2. sqlc 重新生成（models.go）
   ↓
3. 修改 session/session.go（读写新字段）
   ↓
4. 修改 config/config.go（新增 Compact 配置）
   ↓
5. 修改 agent/agent.go（集成 compact 检查）
   ↓
6. 扩展 compact.go（compactDraft, compactReview, mergeCompactResult）
   ↓
7. 新建 templates（compact.md, compact_review.md）
   ↓
8. 测试验证
```

---

## 5. 风险与缓解

| 风险 | 缓解 |
|------|------|
| DB schema 变更影响现有功能 | 加列（DEFAULT NULL）不影响现有查询 |
| sqlc 重新生成导致编译错误 | 先完成 migration 再运行 sqlc generate |
| 新 StopWhen 替换旧逻辑 → 行为变更 | 保留旧的 DisableAutoSummarize 语义；Compact 用独立配置 |
| LLM 调用失败 | 降级路径：仅截断 tool outputs |
| 连续失败过多 | Circuit breaker：连续 3 次失败后仅截断 |
| 配置向后兼容 | Compact 字段 nil 时启用默认配置 |

---

## 6. 验收标准

1. Migration 可正常执行且不影响现有数据
2. sqlc 生成的代码编译通过
3. `go test ./internal/agent/` 全部通过（Phase 1 + Phase 2 测试）
4. `go test ./internal/session/` 全部通过
5. `go test ./internal/config/` 全部通过
6. `go build ./...` 全项目编译通过
