# GoalOS × pi LLM 层迁移：第十轮 WIP checkpoint

> **WIP checkpoint, not for merge。** 日期：2026-10-28。分支：`fix/20261028-round10-wip-checkpoint`。不 push、不 merge。

## 结论先行

- **选中候选 A**：展开 `criteria`/`analysis` 的直接 object `$ref`，保留 properties/required/`additionalProperties:false`，并在工具描述与 prompt 明确“对象而非 JSON 字符串”。生产 parser 仍是直接对象解析；没有接入 coercion，也没有恢复 Content 成功兜底。
- **本地 Ollama qwen3.8 Align/Analyze 生产确认达标**：N=20、三个目标、Named ToolChoice；生产 Align/Analyze、原始独立 schema 均 20/20，coerced call rate=0%。Wilson 95%=[0.838875,1.000000]；零失败仅对应 N=20 精确二项失败率 95% 上界 13.91%，不是稳定性证明。
- **本地 Plan 生产确认未达标**：N=20、三个目标、Required ToolChoice；生产 Plan、生产 parse、独立 schema、完整成功均 7/20。13 次均为 5 分钟 context deadline exceeded，HTTP=0、无工具信封。Wilson 95%=[0.181192,0.567146]，数字退出码 1。
- 因此**不得宣称整体 L 级完整或迁移完成**。云端 Provider 未请求，固定记为“未验证”；H-a/H-b/B/S2/Check/S3 仍交 missionengine 与治理负责人，本批未修改这些生产引擎，也未重跑十分钟点火。

## 本地代码 checkpoint

| 批次 | commit | 范围 |
|---|---|---|
| LLM/adapter+faux 原子批 | `f0876eb9f0f96d67f61dfc1c4005a8a20eb326ce` | 标准 tool 类型与 OpenAI 兼容适配、Align/Analyze A、faux、离线回放及合同测试、MultiLLM 调用侧适配 |
| 配置批 | `d3af19d2b3c55a50849e6de4a150800eacfbc53c` | `tools:*bool` 三态校验、主 Provider 与 Plan fallback fail-closed、启动配置错误禁止回退默认配置 |
| 文档/manifest 批 | 本文件与 `llm-round10-evidence-manifest.yaml` | 只记录证据索引、测量结论和未提交范围，不含原始 LLM 交换 |

LLM/adapter 与 faux 合并为一个原子批，是因为 faux 依赖新 ToolChoice/角色/ID 类型，生产 GoalAgent 改协议后相关测试必须同步更新，且测试间已有 helper 依赖；拆出独立红中间提交没有收益。

## 隔离快照验证

- staged 快照 tree：`8265d1ffb6e66266966281f0ada670b9fdc123a1`。
- 快照由 `git checkout-index` 导出，只含 index，不含未跟踪 live 驱动或其他工作树 WIP。
- `internal/llm/...`、定向 missionengine、定向 scheduler、`internal/config` 均退出 0；`cmd/goalos` 编译检查退出 0。
- 两个代码提交后的 `HEAD^{tree}` 与上述已测试 tree 完全一致。
- 工作树最终固定闸另行全部退出 0；scheduler 的真实 DualProvider 用例因无云密钥按原测试显式 SKIP，不能据此写云端已验证。
- 完整 `make ci` 未在本轮重跑，不宣称全仓 CI/race/vettool 全绿。

## 未提交范围

- AT-7/驱动、`test/ignitionkit/`、`test/semanticwal/` 与四个真实探针驱动留在工作树。`test/` 不在 GIT-RULES 规则 5 的允许提交范围，不能借 checkpoint 指令自行豁免。
- `a10_analyze_timeout_test.go`、`completion_criteria_contract_test.go` 依赖其他既有工作树 WIP，不孤立纳入干净快照；最终工作树固定闸已覆盖并通过。
- 其他引擎、治理、调度、sandbox、状态投影及混合在 `main.go`/`config.go`/`daemon.yaml.example` 的无关 WIP 均未纳入代码提交。
- 证据目录与原始 LLM 交换不入库；只在本目录旁的 YAML manifest 记录证据索引与哈希。

## 证据入口

- 最终报告：`../开发文档/L级验收报告-round10-20261028.md`
- 离线回放、候选筛选、Align/Plan 生产双侧表、配置与外盘检查：`../开发文档/证据/round10-handoff-20261028/`
- 最终闸口与快照日志：`../开发文档/证据/round10-checks-20261028/`
- 逐 artifact 路径和 SHA-256：`llm-round10-evidence-manifest.yaml`
