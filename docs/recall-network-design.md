# 故事召回网络设计

## 目标

管理台的关系图用于人查看人物和关系。召回网络用于模型写作时从故事记忆中找回可用事实：输入当前 prompt，返回少量、相关、带来源和范围的上下文。两者共用故事记忆，但布局、排序和用途分开。

首版不引入 Neo4j 等独立图数据库。PostgreSQL、pgvector 和现有 `memory_items` 足够承载向量召回、关键词检索与关系扩展；等规模和查询数据证明有需要，再考虑拆分。

**实现状态：** 已上线 `story_recall` MCP 工具与 `/api/recall`。首版已实现范围约束、embedding + 全文混合排序、人物/关系共现扩展、token 预算、来源字段、候选显式开关以及 reader/POV 秘密过滤。实体别名表和显式事件因果边仍是后续增强项；当前网络从可见记忆和关系端点动态构建，不额外维护独立图数据副本。

管理台将伏笔和秘密合并到「悬念」入口，但保留 `data.story_view=foreshadow|secret`。伏笔代表未解问题或等待回收的线索；秘密代表已经成立但角色间知情不同的事实。这个区分是召回权限和人物 POV 过滤所需，不能在存储层抹平。

## 交互闭环

```mermaid
sequenceDiagram
    participant U as 用户
    participant M as 对话模型 / MCP 客户端
    participant SME as Story Memory Engine
    participant DB as PostgreSQL + pgvector

    U->>M: 当前 prompt
    M->>SME: story_recall(session_id, prompt, POV)
    SME->>DB: 范围过滤、混合检索、图扩展
    DB-->>SME: 记忆候选及关联边
    SME-->>M: 精简 context pack + 来源 + 置信度
    M->>U: 结合故事记忆生成回答
    M->>SME: story_ingest(新一轮对话 / 新剧情)
    SME->>DB: 抽取候选并存入当前线程
```

MCP 是模型和 SME 之间的工具协议，不能自动拦截每条用户消息。客户端的系统提示应要求模型：回答故事问题前调用一次 `story_recall`；生成新剧情后，把新增对话或剧情段落交给 `story_ingest`。写入仍进入待审核候选，避免模型输出未经确认就改写正式记忆。

## 记忆网络

### 节点

| 节点 | 来源 | 例子 |
| --- | --- | --- |
| 人物 / 地点 / 物件 | `character`、关系端点及显式实体 | 人物、住址、关键物品 |
| 事件 / 剧情 | `event`、`plot`、`checkpoint` | 已发生事件、阶段结论 |
| 状态事实 | `state`、有效的世界设定 | 当前身份、持有物、关系状态 |
| 伏笔 / 秘密 | `data.story_view` | 待回收线索、信息差 |
| 原文来源 | `source_session_id`、`source_text` | 对话轮次和原始片段 |

每个节点保留现有范围、状态、置信度、更新时间和来源。候选节点默认不进入正式写作召回；工具允许显式 `include_candidates` 时，必须在返回项中标成“待确认”。

### 边

首批边从已结构化数据生成，并带来源记忆 ID，避免把模型猜测伪装成确定事实：

- 实体到记忆：`mentions`、`participates_in`、`owned_by`
- 记忆到记忆：`causes`、`before`、`after`、`continues`、`foreshadows`、`resolves`
- 知识状态：`knows`、`does_not_know`、`hides_from`
- 版本关系：`supersedes`、`contradicts`

召回网络边与管理台显示的角色关系不是一回事。例如“林凡是苏晴的儿子”是角色关系；“匿名信出现后引发调查”是记忆关联。前者供人物视图使用，后者供多跳召回使用。

## 召回算法

1. **解析范围**：通过 `session_id` 使用现有 `resolve`，限定当前线程及其祖先共享范围。召回过程中的每一次图扩展都重新遵守相同范围，不能沿边读到兄弟线程私有内容。
2. **构造查询**：当前 prompt 与可选的最近一轮摘要拼成查询文本；用 SiliconFlow embedding 编码，同时保留关键词和明确人名。
3. **混合取种子**：从向量相似度、全文匹配、精确人物/别名匹配分别取候选。先过滤归档和已被替代内容。
4. **图扩展**：从高分种子扩一跳，优先补充相关人物、当前状态、事件前后因果、相关伏笔和秘密。限制扩展数量与跳数，防止关系网太密时带回整本故事。
5. **重排与去重**：综合语义、关键词、实体命中、关联强度、置信度、时间有效性和范围优先级。相同事件、同一状态的历史版本合并；冲突状态同时返回“当前值”和“旧值已被替代”的来源说明。
6. **组装 context pack**：按人物与关系、当前状态、相关事件、伏笔、秘密分区，控制 token 预算。每条带 `memory_id`、scope、confidence、时间和来源摘要。

建议默认预算从 2,500–3,500 tokens 起步，并让调用方可传 `max_context_tokens`。每类设置上限，避免剧情记录挤掉关键状态，也避免一次召回整批秘密。

## `story_recall` MCP 草案

输入：

```json
{
  "session_id": "活动 session UUID",
  "prompt": "当前用户的问题或续写要求",
  "recent_turns": "可选，最近对话摘要",
  "pov_character": "可选，当前视角人物",
  "audience": "author",
  "max_context_tokens": 3000,
  "include_candidates": false
}
```

输出以 JSON structured content 为主，并附一段可以直接作为模型上下文使用的 `context_text`：

```json
{
  "context_text": "...带分区标题的紧凑记忆...",
  "items": [
    {
      "memory_id": "...",
      "kind": "state",
      "title": "...",
      "content": "...",
      "confidence": "confirmed",
      "scope_type": "THREAD",
      "source_session_id": "...",
      "score": 0.84
    }
  ],
  "counts": {"characters": 2, "events": 3, "foreshadows": 1, "secrets": 1},
  "warnings": []
}
```

MCP 返回正文应明确：把记忆当作故事事实依据；保留不确定性；出现冲突时按有效状态和来源时间判断；不得把未解决伏笔说成已发生结局。

## 秘密和视角

- `audience=author`：可召回完整故事真相，但把秘密标成作者侧信息，不把它混进角色已知事实。
- `pov_character` 有值：只将该人物 `knows` 的秘密放进角色可知上下文；`does_not_know` 的信息仅可作为不泄露的幕后约束，或完全省略。
- `audience=reader`：秘密默认不返回，除非当前 prompt 明确要求作者揭示或解释该秘密。
- 输出始终标明秘密状态和来源，不把推断升级成确认事实。

## 与现有工程的衔接

当前已有 pgvector embedding、全文索引、范围解析、`memory_search`、`story_context`、`story_ingest` 和 `story_recall`。`story_recall` 已根据当前 prompt 打包上下文并做人物/关系共现扩展；暂未保存独立的别名索引或事件因果边。

推荐新增顺序：

1. 增加实体别名索引和 `memory_entity_links`，从人物、关系、事件候选建立可追溯连接。
2. 增加记忆关联边表，先支持时间、因果、伏笔回收、状态替代和知识状态。
3. 用调用日志和人工反馈调召回排序；当前日志记录候选数、打包条数、token 估算、耗时和 embedding 状态，不记录完整 prompt。
4. 最后再考虑查询改写或轻量 reranker。基础召回稳定前不增加多个 LLM 调用，避免延迟和成本失控。

## 验收用例

- prompt 点名人物时，召回该人物当前档案、有效状态和关键关系。
- 语义描述不含人物名时，也能找回相关事件，并扩展到直接关联人物。
- 查询某个旧约定时，找到约定和后续是否兑现的事件；未兑现时保留为伏笔。
- 当前线程查不到兄弟线程私有记忆；故事共享记忆仍可查。
- 角色视角不会被注入其尚不知道的秘密。
- 新状态替代旧状态时，默认只把新状态当当前事实，必要时附旧值来源。
- 返回上下文严格受 token 上限约束，并且每条记忆可追溯到记忆 ID 和源 session。
