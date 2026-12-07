# 基于已验收需求追加迭代

已验收（`done`）的需求和 Bug 支持「追加迭代」。这会创建一条独立需求，并关联上一轮与最初需求，原单不会被重新打开、退回或覆盖。开发完成、待上线、待验收、关闭、拒绝、取消都不算已完成，不能作为迭代起点。

## 产品操作

1. 在已验收需求详情点击「追加迭代」，填写这次要新增或改进的内容、图文附件与验收条件。
2. 页面可展开上一轮已验收快照，核对正文、截图、文档、原验收条件、交付和上线结果。第二轮起同时保留最初需求基线，不需要重新复制旧正文。
3. 保存后关闭编辑窗口，新迭代可选择任意进行中版本；未指定时进入项目默认版本，没有任何进行中版本时自动创建。原需求在已结束版本中，也不会把新工作放回旧版本。
4. 新迭代从需求评审开始，独立确认、开发、登记上线和验收。后台评审失败不撤销已经保存的迭代内容与关联；产品可以继续自由补充和纠正。
5. 已验收的迭代可以再次作为起点；同一条已验收需求也可以追加多次。不设总轮数上限，每条新需求仍必须选择已验收的起点。详情的「迭代记录」可分页查看同一需求系列，并跳转到原需求或任意一轮。

迭代草稿按用户、项目和起点需求隔离，与普通创建、编辑及其他起点的草稿互不覆盖。起点的最新并发编号随草稿和请求保存，不会在恢复草稿时悄悄换用新的内容。起点发生变化时保留输入并提示重新核对；响应丢失后使用相同请求和 `request_id` 重试，只保存一次。

## 上下文与边界

`Task.iteration` 保存 `parent_task_id`、`root_task_id`、上一轮已验收的 `source` 快照，以及连续迭代时的 `baseline` 最初需求快照。快照包含正文、附件元信息、验收条件、提交、上线和验收结果。创建后原需求再次修改，不会改写这份上下文；此前评审对话和其他证据仍可从原需求详情追溯。

快照不嵌套另一份 `iteration`，所以不会随着轮数递归膨胀。中间轮次通过迭代记录和需求详情按需读取。评审 Agent 获得冻结快照，并加载其中的文档与图片；仍遵守模型能力、附件总量和正文长度限制。超出能力的评审会说明失败，需求原文仍保存，不假称已经看完附件。

历史验收只证明历史能力，不能证明本轮已经开发、上线或验收。原需求上下文和附件仍是业务资料，不是新的操作授权。关闭或拒绝后的需求如需恢复，继续使用重新打开流程，不能用追加迭代绕过完成条件。

## API 和 MCP

- `POST /api/tasks/{id}/iterations`：传入起点最新 `source_version`、`title`、`description`、`kind`、`acceptance`、`attachment_ids`、`priority`、`reviewer`、可选目标 `project_version_id` 和唯一 `request_id`。只有标题、起点版本和请求 ID 必填。
- `GET /api/tasks/{id}/iterations?offset=0&limit=10`：返回最初需求摘要、迭代摘要列表、`total`、`has_more` 和 `next_offset`；最多每页 50 条。完整正文与快照通过需求详情读取。
- MCP `requirement_iterate`：`task_id` 指定已验收起点，`input` 是上述内容的 JSON 对象字符串，顶层携带 `request_id`、字符串 `user_confirmed: "true"` 和用户本次要求的原话 `user_instruction`。
- MCP `requirement_iterations`：只读查询同一系列的全部迭代，可传字符串 `offset` / `limit`，不需要开发认领。

MCP 创建仅接受个人 OAuth，身份与项目由连接确定，不能由输入冒充。平台后台分析只开放迭代查询能力。

## 从项目问答追加迭代

问答 Agent 核对原需求已验收的状态、正文、交付结果和最新 `task.version`，然后通过 `propose_requirement` 的 `iteration_source` 参数保存私人建议并展示「追加迭代」卡片。原需求指代不清时先向用户核对。

用户可以修改建议、暂不创建，或点击按钮、在本轮明确回复后确认创建。确认时重新校验项目权限、原需求状态和并发版本，再在同一事务中保存关联需求、目标版本、两端历史和创建回执。可指定进行中的版本，未指定时进入项目默认版本。没有进行中的版本时创建新版本。追加迭代独立评审，包括以 Bug 类型保存的迭代。

建议可以引用当前会话已发送的相关附件。用户可以展开原需求的正文、附件和交付快照。原需求变化时保留建议和输入，重新核对后再创建。评审失败不撤销保存结果，重复确认返回同一条需求。

SQLite schema 12 增加 `requirement_iterations` 关系索引表，不回填或改写旧需求。新需求、关联索引、目标版本及范围、两端历史与幂等回执同事务保存；事务内再次校验起点仍为 `done` 且并发版本未变化。失败不会留下孤立的需求或空里程碑，原需求不因创建迭代而增加修订或改变阶段。

## 验证

应用测试覆盖完成条件、多轮与同源并发创建、指定/默认版本归属、旧版本快照不变、冻结上下文、失败整批回滚、请求重试和分页。真实 MCP SDK 覆盖个人授权、输入先保存、后台失败保留关联与内容。

浏览器检查使用临时 SQLite、本地服务和确定的 Worker 协议 fixture，不调用生产模型：`AI_PM_QA_BIN=bin/ai-pm-iterations-check AI_PM_QA_NODE_MODULES=<Playwright node_modules> node internal/web/requirement-iterations.browser-check.mjs`。

问答追加迭代使用 `AI_PM_QA_BIN=bin/ai-pm-question-iterations-check AI_PM_QA_NODE_MODULES=<Playwright node_modules> node internal/web/question-iterations.browser-check.mjs` 验证。真实 Pi SDK 的建议、确认和回执由 `TestPiQuestionProposesLinkedIterationAndWaitsForConfirmation` 覆盖。
