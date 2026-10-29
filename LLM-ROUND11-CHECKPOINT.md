# GoalOS × pi LLM 层迁移：第十一轮 WIP checkpoint

> **WIP checkpoint, not for merge。** 日期：2026-10-29。分支：`fix/20261028-round10-wip-checkpoint`。不 push、不 merge。

## 结论先行

- r10 Plan 的 20 次生产测量拆为：预算内可用性 7/20，Wilson 95%=[0.181192,0.567146]；已返回后的条件有效性 7/7，Wilson 95%=[0.645670,1.000000]。后者全部来自 G1，不能外推到 G2/G3。
- 13 次仅表示 300 秒右删失。失败与目标完全对应：G1=7/7、G2=0/7、G3=0/6；跨目标 iid 假设不成立，pooled 中位数与区间结论已降级。
- 第十一轮原生 `/api/chat` 流式诊断严格串行 N=6，G2/G3 各 3 次：6/6 `idle_timeout`，0 个有效 tool call，0 次 loop cutoff，预登记分类 **I=6，非 S**。因此未启动内部流式生产实现。
- 直接原因证据：运行环境实测 100% CPU、size_vram=0，生成速率远低于 8.26/47.75 tokens/s 对照；服务端持续生成后被取消，不是排队未执行。若不被取消最终能否产出有效 tool call仍无法判别。

## 本提交范围

本提交只包含本说明与 `llm-round11-evidence-manifest.yaml`。第十一轮没有修改生产 LLM、引擎、parse、schema 或拒绝判据；没有恢复 Content 成功兜底，没有修改六断言。

诊断探针 `internal/missionengine/plangoal_stream_diagnostic_live_test.go` 与其余四个 live 驱动仍留在工作树：它们依赖未入库的 `test/ignitionkit`，孤立提交会使干净快照缺依赖。GIT-RULES 规则 5 不允许提交 `test/`，本批不擅自豁免。

AT-7 初版、`test/bash_resolve_test.go` 和 presence compliance 文件已在 `adf4f4399f80465649759f91549a1aff31314abb` 中；当前 presence 文件与 bash_resolve 无残差。当前 `test/ignition_driver_test.go` 的后续残差仍受 test/ 白名单阻塞。

其他引擎、治理、调度、sandbox、状态投影与 main/config/daemon 的非本批残差不改、不提交，只保留仓库外快照。完整逐路径分类见 `开发文档/证据/round11-handoff-20261029/worktree-classification.md`。

## 证据与已知红项

- 流式证据包 36/36 manifest 项复核通过，密钥形态扫描 0 命中；清理后 `/api/ps={"models":[]}`。测试进程退出码 0 只表示诊断和封存完成，不表示 Plan 通过。
- r10 Align/Analyze 的 20/20 只适用于本地 Ollama qwen3.8；Plan 仍未达标，云端未验证。
- I 类 GPU/思考预算候选只有预登记，未执行新的 N=15/N=60 缓解测量。云端只列需求，未寻找或使用凭据。
- 完整 `make ci` 未在本轮重跑，不宣称全仓 CI/race/vettool 全绿。H-a/H-b/B/S2/Check/S3 仍交负责人；未重跑十分钟点火。
- 最终报告：`../开发文档/L级验收报告-round11-20261029.md`；隔离测试、提交、快照和外盘日志在 `../开发文档/证据/round11-checks-20261029/` 与 `round11-handoff-20261029/`。
