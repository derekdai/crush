# Chat Session Compact — 方案设计文档

> 状态: 方案设计 | 日期: 2026-05-23 | 参考: gemini-cli, Claude Code, Copilot CLI, Aider
> 更新: 二阶段 compact (draft → review) + callback 进度反馈 + 架构对齐（sessionAgent 内部闭环）

---

## 1. 现状分析

### 1.1 Crush 当前机制

Crush 已有一套 auto-summarize 机制（`internal/agent/agent.go`），核心流程：

```
Run() → StopWhen(接近context window) → Summarize() → 下次Run()从SummaryMessageID截断历史
```

**关键设计点：**

| 维度 | 当前实现 |
|------|---------|
| 触发条件 | `StopWhen` 条件：剩余token ≤ buffer（200K+模型: 20K buffer, 小模型: 20% window） |
| 触发时机 | 在一次 `Run()` 的 step 之间（tool call 循环中） |
| 压缩方式 | 整段历史 → LLM 用 `summary.md` prompt 生成一段摘要文本 |
| 摘要模型 | **大模型**（`largeModel`），与主对话相同模型 |
| 摘要产物 | 一条 `IsSummaryMessage=true` 的 Assistant 消息存入 DB |
| 历史裁剪 | `getSessionMessages()` 发现 `SummaryMessageID` 后，丢弃之前所有消息，摘要消息 role 改为 User |
| 继续对话 | 如果 summarization 时有未完成的 tool calls，排队重新发起 Run（带 preamble） |
| Token 计数 | `CompletionTokens` 重置为摘要输出 tokens, `PromptTokens = 0` |
| 配置项 | `disable_auto_summarize`（bool，json config） |
| 压缩 prompt | `internal/agent/templates/summary.md`：自由文本格式，要求 Current State / Files & Changes / Technical Context / Strategy / Next Steps |

### 1.2 当前机制的问题

1. **触发阈值不合理**：200K 模型剩 20K 才触发（已用 90%），此时"context rot"已严重，模型性能已下降
2. **整段压缩无增量**：每次压缩都重新处理整段历史，没有 `previous snapshot → update` 的增量能力
3. **无最近消息保留**：所有历史都被抛弃，只留一条摘要——最近的关键交互细节丢失
4. **无 tool output 裁剪**：摘要时把所有 tool output 原样发给 LLM，可能超出摘要模型的 context
5. **无自我校验**：生成的摘要质量没有验证，可能遗漏关键信息
6. **无失败降级**：summarize 失败无 graceful degradation（除 cancel 外就是 error）
7. **用大模型做摘要**：浪费 token/cost，且不一定比小模型摘要质量好
8. **无压缩阈值配置**：仅 `disable_auto_summarize` 一个开关，无法精细控制
9. **摘要格式非结构化**：自由文本，难以合并增量 summary

---

## 2. 竞品对比分析

### 2.1 gemini-cli

**双层压缩体系：**

| 特性 | Legacy ChatCompressionService | ContextManager (新) |
|------|------|------|
| 触发 | 50% context window（可配，默认 0.5） | `historyWindow.maxTokens` 触发 |
| 分割策略 | 保留最后 30% verbatim，压缩前 70% | 基于 node graph + tiered budget |
| 摘要模型 | 压缩专用模型（`chat-compression-*`），比主模型便宜 | 同样 |
| 增量能力 | 检测已有 `<state_snapshot>` 并指令 LLM 整合 | 基于 node 的增量蒸馏 |
| 结构格式 | XML `<state_snapshot>` 结构 | 类似 |
| 自校验 | "Probe" 机制：二次 LLM 调用让模型自我批评 | 无 |
| 防膨胀 | 压缩后 token 计数，若膨胀则拒绝 | 有 |
| 失败降级 | `hasFailedCompressionAttempt` flag → 仅截断 tool outputs | 有 |
| tool output 裁剪 | **Reverse Token Budget**（50K budget），超出的保留最后 30 行 | 有 |
| 分割点安全 | 只在 user message (非 functionResponse) 处分割 | 有 turn boundary 保护 |

### 2.2 Claude Code

- 触发阈值：**95%** context window（偏高）
- 重注入机制：压缩后将最近访问的 5 个文件、plan、skill、tool 定义重新注入
- 可定制压缩 prompt
- 3 次连续失败即停止（circuit breaker）
- Cache 复用：压缩 session 复用主对话的 prompt cache

### 2.3 Copilot CLI

- 触发阈值：**80%** 后台触发，95% 阻塞式强制
- 多部件重建：摘要 + 原 user messages (capped) + plan + todo + skill 名
- tool-call 边界安全
- Request-time truncation 作为最后防线
- Checkpoint 系统：支持 session 恢复

### 2.4 Aider

- 预防为主：repository map（tree-sitter + PageRank）限制初始 context
- `/clear` + `/drop` 手动管理
- `--max-chat-history-tokens` 触发自动 summarization
- 推荐模式：每次 diff 后 `/clear`，依赖 git commit 作为持久记录

### 2.5 共同模式总结

```
┌─────────────────────────────────────────────────────┐
│                    共同模式                          │
│                                                     │
│  1. 分割历史 → 压缩旧部分 + 保留新部分                │
│  2. 使用更便宜/专用模型做摘要                         │
│  3. 结构化摘要格式（XML/JSON）方便增量合并             │
│  4. 防膨胀检查                                       │
│  5. 失败降级策略                                     │
│  6. 关键状态重注入（files, todos, plan）              │
└─────────────────────────────────────────────────────┘
```

---

## 3. 设计方案

### 3.1 设计目标

1. **更早触发**：在 context rot 之前，而非 "last minute"
2. **保留最近上下文**：最近的交互细节不应丢失
3. **增量压缩**：多次压缩时合并 prior summary，不丢失长期信息
4. **工具输出智能裁剪**：避免大块 tool output 浪费摘要 context
5. **二阶段校验**：draft（no think）+ review（no think diff），用更强的模型做交叉审查
6. **优雅降级**：压缩失败时仍能继续
7. **可配置**：阈值、保留比例、摘要模型、review 模型均可配置
8. **用户可见反馈**：每个阶段通过 callback 向上报告进度，TUI 实时渲染状态
9. **成本优化**：compact 用专用模型，review 用大模型做轻量 diff

### 3.2 架构概览

**与现有层级的关系**：

```
Workspace → Coordinator → sessionAgent.Run()
                              │
                              ├── compact 完全在 sessionAgent 内部闭环
                              ├── Coordinator 不参与 auto compact
                              └── 手动 compact 命令（v2）再加 Coordinator.Compact()
```

**compact 流程**（在 `sessionAgent.Run()` 的每个 step 之后触发）：

```
Run() loop
  │
  ├── 每个 step 后: checkCompactNeed()
  │     │
  │     ├── 计算 context 使用率 (PromptTokens + CompletionTokens) / ContextWindow
  │     ├── 若 history 总 token < minHistoryTokens → 跳过（避免过早 compact）
  │     ├── 若 >= compactThreshold → shouldCompact = true
  │     ├── 若 >= forceCompactThreshold → force = true
  │     └── 检查当前 step 是否在安全点（无未完成的 tool calls）
  │           └── 若不在安全点 → 推迟到下个 step
  │
  ├── step 完成，shouldCompact:
  │     │
  │     ├── 1. splitHistory()                        ← compact.go (纯函数)
  │     │      ├── 用 approxTokenCount() 估算 token（非 char 长度）
  │     │      ├── 计算 split point: 保留最后 preserveRatio 的消息（按 token）
  │     │      ├── 完整 turn 定义: 从一条 user(非 tool result) 到下一条 user 之前
  │     │      ├── 分割点必须在两个完整 turn 之间
  │     │      └── 返回: historyToCompact + historyToKeep
  │     │
  │     ├── 2. truncateToolOutputs()                  ← compact.go (纯函数)
  │     │      ├── 在 historyToCompact 中反向遍历
  │     │      ├── 保留最近 tool outputs 完整
  │     │      ├── 超出 budget 的截断为最后 N 行
  │     │      └── 返回: truncatedHistory
  │     │
  │     ├── 【P1: DRAFT】3. compactDraft()            ← compact.go (调用 LLM)
  │     │      ├── 使用 compactModel（no think，禁用 tools）
  │     │      ├── System prompt: compact.md（结构化 JSON 格式）
  │     │      ├── 若有 prior snapshot → anchor instruction（增量合并）
  │     │      ├── → onCompactProgress(PhaseDraft, started)
  │     │      ├── 生成 draft snapshot JSON
  │     │      ├── JSON 解析失败 → retry（最多 2 次）
  │     │      └── → onCompactProgress(PhaseDraft, done, stats)
  │     │
  │     ├── 【P2: REVIEW】4. compactReview()          ← compact.go (调用 LLM)
  │     │      ├── 使用 reviewModel（no think，禁用 tools）
  │     │      ├── 输入: historyToCompact + draft snapshot
  │     │      ├── Prompt: "List ONLY what was MISSED, MISREPRESENTED, or UNNECESSARY.
  │     │      │          Be brief. Do NOT rewrite the summary."
  │     │      ├── → onCompactProgress(PhaseReview, started)
  │     │      ├── 调用 LLM，获取 review notes
  │     │      ├── 若 review 指出遗漏/错误 → patch draft snapshot
  │     │      ├── 若 review 通过 → draft 即为 final
  │     │      └── → onCompactProgress(PhaseReview, done, stats)
  │     │
  │     ├── 5. verifyCompact()                        ← compact.go (纯函数)
  │     │      ├── 计算 newTokenCount（compact 后 history 的 token）
  │     │      ├── 若 > originalTokenCount * 1.1 → COMPACT_FAILED_INFLATED（10% 容差）
  │     │      ├── 若 summary 为空 → COMPACT_FAILED_EMPTY
  │     │      └── 否则 → COMPACT_SUCCEEDED
  │     │
  │     ├── 6. mergeCompactResult()                   ← sessionAgent 内部
  │     │      ├── 构建新的 history:
  │     │      │   [system prompt]
  │     │      │   [compact summary as user message]
  │     │      │   [acknowledgment as assistant message]
  │     │      │   [historyToKeep verbatim]
  │     │      ├── 存入 Session.CompactionMessageID（新字段，不复用 SummaryMessageID）
  │     │      ├── getSessionMessages() 优先检查 CompactionMessageID，其次 SummaryMessageID
  │     │      └── 重置 token counters
  │     │
  │     └── 7. 降级路径
  │            ├── hasFailedCompactAttempt → 仅截断 tool outputs（no LLM call）
  │            └── 连续失败 3 次 → circuit breaker（仅截断）
  │
  ├── → onCompactProgress(PhaseMerge, done, stats)
  └── continue Run() with compacted history
```

**架构决策**：

- **compact 不经过 Coordinator**：auto compact 是 Run loop 内部行为，与 provider 构建/token 刷新无关。Coordinator 零改动。
- **compact 不经过 notify 包**：进度反馈通过 callback（`OnCompactProgress`）注入，不扩展 `notify.Notification`，保持其职责单纯。
- **compact.go 不访问 DB**：纯逻辑 + LLM 调用，输入输出均为 `[]message.Message` 和 `CompactSnapshot`。DB 操作（mergeCompactResult）留在 sessionAgent 中。

### 3.3 用户可见的进度反馈

Compact 过程通过 callback（`OnCompactProgress`）向 TUI 报告阶段性状态。callback 由 `sessionAgent` 的调用者（`Coordinator`）在构建 agent 时注入，TUI 通过监听 pubsub 间接获取。

**callback 签名**：

```go
// OnCompactProgress is called at each compact phase transition.
// Called synchronously during compact; the receiver should be fast.
type OnCompactProgress func(phase CompactPhase, status string, stats CompactStats)
```

**TUI 中期望的显示效果**：

```
┌─ Compact Progress ──────────────────────────────┐
│                                                   │
│  [1/4] Preparing history...                done  │
│  [2/4] Generating draft summary...         done  │
│        Compressed 85K → ~2K tokens (97%↓)        │
│  [3/4] Reviewing with large model...       done  │
│        ✓ No missing information                  │
│  [4/4] Merging compacted history...        done  │
│        Session context: 112K → 34K tokens        │
│                                                   │
└───────────────────────────────────────────────────┘
```

**各阶段 payload**：

| Phase | status="started" | status="done" | status="failed" |
|-------|-------------------|---------------|-----------------|
| `split` | — | `{history_tokens, keep_tokens, compact_tokens}` | — |
| `draft` | — | `{draft_tokens, compression_ratio}` | `{error}` |
| `review` | — | `{issues_found, issues_fixed, review_passed}` | `{error}` |
| `merge` | — | `{old_total_tokens, new_total_tokens, token_savings}` | — |

**不扩展 `notify` 包**：compact progress 是 TUI 关注的内联进度，不属于 `notify.Notification`（桌面通知/agent 完成事件）。保持 notify 包职责单一。

### 3.4 核心数据结构

#### Compact 结果类型

```go
type CompactStatus int

const (
    CompactSucceeded              CompactStatus = iota
    CompactNoop                                  // 不需要压缩
    CompactFailedInflated                        // 摘要后 token 膨胀
    CompactFailedEmpty                           // 摘要为空
    CompactFailedTokenCountError                 // token 计数 API 失败
    CompactFailedJSONParse                       // JSON 解析失败（含重试耗尽）
    CompactFailedReview                          // review 阶段失败（回退到 draft）
    CompactTruncatedOnly                         // 仅截断 tool outputs
    CompactCircuitBreakerOpen                    // 连续失败过多次
)
```

#### Callback 类型

```go
// CompactPhase identifies which stage of compact is executing.
type CompactPhase string

const (
    CompactPhaseSplit  CompactPhase = "split"
    CompactPhaseDraft  CompactPhase = "draft"
    CompactPhaseReview CompactPhase = "review"
    CompactPhaseMerge  CompactPhase = "merge"
)

// CompactStats carries per-phase statistics.
type CompactStats struct {
    HistoryTokens    int64   // 原始 history token 数（split done）
    KeepTokens       int64   // 保留部分的 token 数（split done）
    CompactTokens    int64   // 待压缩部分的 token 数（split done）
    DraftTokens      int64   // draft snapshot 的 token 数（draft done）
    CompressionRatio float64 // 压缩率 draft/compact_tokens（draft done）
    IssuesFound      int     // review 发现的问题数（review done）
    IssuesFixed      int     // review 修复的问题数（review done）
    ReviewPassed     bool    // review 是否通过（review done）
    OldTotalTokens   int64   // 压缩前总 token（merge done）
    NewTotalTokens   int64   // 压缩后总 token（merge done）
    TokenSavings     int64   // 节省的 token（merge done）
    Error            string  // 错误信息（failed）
}

// OnCompactProgress is injected into sessionAgent at construction.
type OnCompactProgress func(phase CompactPhase, status string, stats CompactStats)
```

#### Compact 配置

```go
type CompactConfig struct {
    // 触发阈值：context 使用率达到此比例触发 compact（0.0-1.0）
    // 默认 0.5（即 50%）
    Threshold float64

    // 强制触发阈值：达到此比例时跳过失败重试限制，强制压缩（0.0-1.0）
    // 默认 0.85（即 85%）
    ForceThreshold float64

    // 保留最近消息的比例（0.0-1.0，按 token 估算）
    // 默认 0.3（保留最近 30% verbatim）
    PreserveRatio float64

    // 最小 history token 数，低于此值即使达到 threshold 也不触发
    // 默认 30,000（避免过早 compact）
    MinHistoryTokens int64

    // Tool output 截断 token budget
    // 默认 50,000
    ToolOutputTokenBudget int64

    // Tool output 截断时保留的行数
    // 默认 30
    ToolOutputTruncateLines int

    // DRAFT 阶段使用的模型名称（no think）。
    // 为空则使用主模型（large model）。
    CompactModel string

    // REVIEW 阶段使用的模型名称（no think，仅做 diff）。
    // 为空则使用主模型（large model）。
    ReviewModel string

    // JSON 解析失败最大重试次数
    // 默认 2
    MaxJSONRetries int

    // 最大连续失败次数（超过后不再尝试摘要，仅截断）
    // 默认 3
    MaxConsecutiveFailures int

    // 是否完全禁用 auto-compact
    // 默认 false
    Disabled bool
}
```

#### Compact Snapshot 结构（JSON Schema）

```go
type CompactSnapshot struct {
    OverallGoal           string          `json:"overall_goal"`
    ActiveConstraints     []string        `json:"active_constraints"`
    KeyKnowledge          []string        `json:"key_knowledge"`
    FilesModified         []FileChange    `json:"files_modified"`
    FilesRead             []string        `json:"files_read"`
    FilesToModify         []string        `json:"files_to_modify"`
    ArchitectureDecisions []string        `json:"architecture_decisions"`
    Commands              []CommandRecord `json:"commands"`
    Strategy              string          `json:"strategy"`
    Blockers              []string        `json:"blockers"`
    TaskState             []TaskEntry     `json:"task_state"`
    ExactNextSteps        []string        `json:"exact_next_steps"`
}

type FileChange struct {
    Path        string `json:"path"`
    WhatChanged string `json:"what_changed"`
    Why         string `json:"why"`
}

type CommandRecord struct {
    Command string `json:"command"`
    Context string `json:"context"`
    Worked  bool   `json:"worked"`
}

type TaskEntry struct {
    Content string `json:"content"`
    Status  string `json:"status"` // pending | in_progress | completed
}
```

Prompt 中明确指令：**"If a field has no content, use an empty array/list — never make up information."**

#### SessionAgentOptions 扩展

```go
type SessionAgentOptions struct {
    LargeModel           Model
    SmallModel           Model
    SystemPromptPrefix   string
    SystemPrompt         string
    IsSubAgent           bool
    DisableAutoSummarize bool
    IsYolo               bool
    Sessions             session.Service
    Messages             message.Service
    Tools                []fantasy.AgentTool
    Notify               pubsub.Publisher[notify.Notification]
    CompactConfig        *CompactConfig      // compact 配置（nil = 使用默认）
    OnCompactProgress    OnCompactProgress   // compact 进度回调（nil = 不报告）
}
```

### 3.5 关键算法

#### 3.5.1 `splitHistory()` — 历史分割

```
输入: messages[], preserveRatio
输出: (historyToCompact[], historyToKeep[])

1. 用 approxTokenCount() 计算每条消息的 token 数
2. totalTokens = sum(msgTokens)
3. 目标保留 tokens: keepTokens = totalTokens * preserveRatio
4. 从尾部向前扫描 messages:
   - 累加 token 计数
   - 识别完整 turn 边界:
     * 一个完整 turn = 从一条 user 消息（role=user, 非 tool result）
       到下一条 user 消息之前的所有消息
     * 包含: user → assistant → tool results(如有) → assistant(如有)
   - 当越过完整 turn 边界且累加 >= keepTokens 时:
     * 分割点 = 该 turn 的第一条消息
     * 即: 该 turn 及之后属于 historyToKeep
   - 如果找不到合法点，向前继续找（牺牲精确度保安全）
5. 返回分割点之前为 historyToCompact，之后为 historyToKeep
```

#### 3.5.2 `truncateToolOutputs()` — 工具输出裁剪

```
输入: messages[], toolOutputTokenBudget, truncateLines
输出: truncatedMessages[]

1. 从尾部向前遍历 messages:
2. 对每条 tool result 消息:
   - 估算其 token 数（content + metadata）
   - 如果 token 数 > remainingBudget:
     - 截断为最后 truncateLines 行
     - 附加 "[Truncated to last N lines. Original: X tokens]"
   - remainingBudget -= token 数
3. 返回处理后的 messages
```

#### 3.5.3 `compactDraft()` — 快速生成初版 snapshot

```
输入: historyToCompact[], priorSnapshot?, compactModel
输出: draftSnapshot, error

1. 构建 system prompt（compact.md）
   - 指令: 输出严格 JSON，空字段用 [] 或 ""，禁止编造
   - 指令: no thinking（disable reasoning）

2. 构建 messages:
   - historyToCompact（截断后的）
   - 若有 priorSnapshot:
     "A previous <compact_snapshot> exists from earlier in this session.
      Integrate its information — do NOT re-summarize what it already covers.
      Only ADD new information since that snapshot was taken."
   - 最终指令: "Output ONLY the JSON object. No markdown, no preamble."

3. LLM 调用（compactModel，no think，tools disabled）
4. 尝试解析 JSON → CompactSnapshot
5. 若 JSON 解析失败:
   - 重试（最多 MaxJSONRetries 次）
   - 每次重试附加: "Your previous response was not valid JSON. Output ONLY valid JSON."
   - 若耗尽重试 → return CompactFailedJSONParse

6. 返回 draftSnapshot
```

#### 3.5.4 `compactReview()` — 大模型交叉审查

```
输入: historyToCompact[], draftSnapshot, reviewModel
输出: reviewNotes, error

1. 构建 review prompt:
   system: "You are reviewing a conversation summary for completeness and accuracy.
            Your role is QA — find problems, do NOT rewrite the summary."
   user:
     "<original_conversation>
      {historyToCompact 的文本表示}
      </original_conversation>

      <draft_summary>
      {draftSnapshot 的 JSON 文本}
      </draft_summary>

      List ONLY what was MISSED, MISREPRESENTED, or UNNECESSARY in the summary.
      Format:
      - MISSED: <description>
      - WRONG: <what it says> → <what it should say>
      - NOISE: <what can be removed>

      If the summary is accurate and complete, respond with: PASS"

2. LLM 调用（reviewModel，no think，tools disabled）
3. 解析输出:
   - 若 "PASS" → reviewPassed = true, reviewNotes 为空
   - 若有问题列表 → 解析每条 issue 的类型和描述

4. 若有问题:
   - 调用 compactModel 做 patch:
     prompt: "Here is the original draft summary and review notes.
              Update the summary to address ALL review notes.
              Output ONLY the corrected JSON."
   - 解析修补后的 JSON → finalSnapshot

5. 返回 finalSnapshot + reviewNotes
```

#### 3.5.5 `verifyCompact()` — 防膨胀检查

```
输入: originalHistory, compactedHistory
输出: CompactStatus

1. originalTokenCount = estimateTokenCount(originalHistory)
2. compactedTokenCount = estimateTokenCount(compactedHistory)
3. 若 compactedTokenCount > originalTokenCount * 1.1:  // 10% 容差
      return CompactFailedInflated
4. 若 compactedTokenCount == 0:
      return CompactFailedEmpty
5. return CompactSucceeded
```

### 3.6 与现有 `Summarize()` 的关系

**关键区别**：Compact 不是 Summarize 的升级版，是语义不同的机制。

| 维度 | 现有 Summarize | 新 Compact |
|------|--------------|------------|
| 触发方式 | UI 手动命令 `/summarize` | Run loop 自动触发（50%） |
| 目的 | 生成可读的对话摘要（给人看） | 保留关键上下文给 LLM 继续工作 |
| 保留最近消息 | 不保留 | 保留 30% |
| 摘要格式 | 自由文本（Markdown sections） | 结构化 JSON |
| 增量 | 不支持 | 支持 anchor instruction |
| 信息保真 | 不保证 | 二阶段 review（大模型交叉审查） |
| 防膨胀 | 无 | 有（10% 容差） |
| 降级 | 无（除 cancel） | 有（truncate-only → circuit breaker） |
| Tool output 裁剪 | 无 | Reverse Token Budget |
| 专用模型 | 大模型 | compact model（no think）+ review model（no think） |
| 分割安全 | N/A | turn boundary 安全 + 安全点检查 |
| 进度反馈 | 无 | callback → TUI 实时渲染 |
| 架构路径 | Coordinator → sessionAgent | sessionAgent 内部闭环 |

二者**共存**不冲突：

1. Summarize 保留为手动命令（现有 UI `/summarize` action 不动）
2. Compact 新增为自动机制（`sessionAgent.Run()` 内部触发）
3. 配置中 `disable_auto_summarize` 仅控制旧 Summarize 的自动触发；新 Compact 由 `compact.disabled` 控制
4. 旧的 `summary.md` template 保留用于手动 summarize
5. `CrushInfo` 工具的输出增加 `compact` 状态行

### 3.7 文件变更清单（规划）

| 文件 | 变更类型 | 说明 |
|------|---------|------|
| `internal/agent/compact.go` | 新建 | Compact 纯逻辑 + LLM 调用：`splitHistory`, `truncateToolOutputs`, `compactDraft`, `compactReview`, `verifyCompact`。不访问 DB。 |
| `internal/agent/compact_test.go` | 新建 | 单元测试 |
| `internal/agent/templates/compact.md` | 新建 | Compact system prompt（结构化 JSON 输出，no think 指令） |
| `internal/agent/templates/compact_review.md` | 新建 | Review prompt（交叉审查，diff 格式） |
| `internal/agent/agent.go` | 修改 | Run() 中集成 compact 检查 + 调用；`sessionAgent` 增加 compact 相关字段；`getSessionMessages()` 适配 `CompactionMessageID`；`Cancel()` 增加 compact cancel key |
| `internal/config/config.go` | 修改 | 增加 `CompactConfig` 结构体及 `Config.Compact` 字段 |
| `internal/session/session.go` | 修改 | `Session` 增加 `CompactionMessageID` 和 `CompactSnapshotJSON` 字段 |
| `internal/db/sql/sessions.sql` | 修改 | 增加 `compaction_message_id` 和 `compact_snapshot` 列 |
| `internal/db/sql/messages.sql` | 修改 | 增加 `is_compact_message` 列 |
| `internal/db/migrations/` | 新建 | Migration 脚本 |
| `internal/agent/tools/crush_info.go` | 修改 | 显示 compact 配置状态 |
| `internal/ui/` | 修改 | 通过 callback 获取 compact 进度，显示实时进度 UI |

**不改动的文件**：
- `internal/agent/coordinator.go` — auto compact 不经过 Coordinator
- `internal/agent/notify/notify.go` — compact progress 不用 notify 体系，用 callback
- `internal/agent/hooked_tool.go` — 无影响
- `internal/workspace/` — auto compact 不暴露到 workspace 层

---

## 4. 配置 JSON Schema

```json
{
  "compact": {
    "threshold": 0.5,
    "force_threshold": 0.85,
    "preserve_ratio": 0.3,
    "min_history_tokens": 30000,
    "tool_output_token_budget": 50000,
    "tool_output_truncate_lines": 30,
    "compact_model": "",
    "review_model": "",
    "max_json_retries": 2,
    "max_consecutive_failures": 3,
    "disabled": false
  }
}
```

**默认值说明**：

| 字段 | 默认值 | 理由 |
|------|--------|------|
| `threshold` | 0.5 | gemini-cli 默认值，在 context rot 前触发 |
| `force_threshold` | 0.85 | Copilot CLI 的 forced 阈值 |
| `preserve_ratio` | 0.3 | gemini-cli 默认保留 30% |
| `min_history_tokens` | 30000 | 防止在对话早期做无意义的 compact |
| `tool_output_token_budget` | 50000 | gemini-cli reverse budget |
| `tool_output_truncate_lines` | 30 | gemini-cli 默认 |
| `compact_model` | ""（空=用 large model） | 用户可指定更便宜的模型 |
| `review_model` | ""（空=用 large model） | 默认用最强的模型做审查 |
| `max_json_retries` | 2 | 加上首次尝试共 3 次机会 |
| `max_consecutive_failures` | 3 | Claude Code 的 circuit breaker |
| `disabled` | false | 默认启用 compact |

**向后兼容**：`disable_auto_summarize` 仅控制旧 Summarize 的自动行为。`compact.disabled` 独立控制新 Compact。两者不冲突。

---

## 5. 风险与权衡

### 5.1 风险

1. **摘要质量不确定性**：LLM 摘要本质上是 lossy compression，可能遗漏关键决策上下文
   - **缓解**：preserve_ratio 保留最近 ~30% verbatim；structured JSON 确保覆盖关键维度；review 阶段用大模型交叉审查

2. **多次 compact 的衰减**：每次压缩都会损失信息，多次压缩后信息质量递减
   - **缓解**：anchor instruction + prior snapshot 合并机制；circuit breaker 防止无限压缩

3. **分割点破坏对话连贯性**：在不完整 turn 处分割可能导致 LLM 困惑
   - **缓解**：splitHistory 确保只在完整 turn 边界分割；checkCompactNeed 检查当前是否在安全点

4. **config 兼容性**：旧 `disable_auto_summarize` 与新 `compact` 配置的关系
   - **缓解**：两者独立，语义不同。compact 不读 `disable_auto_summarize`，Summarize 不读 `compact.disabled`

5. **JSON 解析失败**：compact model 产生非标准 JSON
   - **缓解**：最多 2 次 retry；失败后降级为 truncate-only

6. **Review 阶段的额外延迟**：draft + review 两个 LLM 调用增加 compact 总耗时
   - **缓解**：两个阶段都用 no think；review prompt 是轻量 diff（输出短）；progress callback 让用户看到进展而非盲等

7. **compact model 与主对话 model 可能共享 token 池**：某些 provider 的 rate limit 按 model group 计算
   - **缓解**：compact 发生在 step 间隙（原本就在等待，只是等待内容不同）；若 compact_model 指定不同 provider，完全隔离

### 5.2 未在 scope 的设计（未来扩展）

1. **子 Agent 架构**：类似 Claude Code/Copilot CLI，子 agent 天然隔离 context——不在本次 scope
2. **Repo map（Aider 风格）**：用 tree-sitter + PageRank 生成代码结构图作为 baseline context——不在本次 scope
3. **Embedding-based context retrieval（Cursor 风格）**：RAG 方式检索相关代码——不在本次 scope
4. **Checkpoint 系统（Copilot CLI 风格）**：持久化 checkpoint 支持 session 恢复——不在本次 scope
5. **用户自定义 compact prompt**：在 crush.json 中覆盖 compact prompt——可在后续版本加
6. **Background compact**：compact 期间继续用未压缩 history 跑 step，完成后再切——v2 考虑
7. **手动 compact 命令**：类似现有 `/summarize`，通过 Coordinator 暴露——v2 考虑

---

## 6. 参考

- [gemini-cli chatCompressionService.ts](https://github.com/google-gemini/gemini-cli/blob/main/packages/core/src/context/chatCompressionService.ts)
- [gemini-cli contextManager.ts](https://github.com/google-gemini/gemini-cli/blob/main/packages/core/src/context/contextManager.ts)
- [Claude Code Context Window Management](https://deepwiki.com/liuup/claude-code-analysis/3.2-context-window-management-and-compaction)
- [Copilot CLI Conversation Compaction](https://deepwiki.com/github/copilot-cli/3.7-context-and-token-management)
- [Aider Repository Map](https://aider.chat/docs/repomap.html)
- [Anthropic Effective Context Engineering](https://www.anthropic.com/engineering/effective-context-engineering-for-ai-agents)