# GoalOS — 面向人类目标的个人操作系统

[![Build & Release](https://img.shields.io/github/actions/workflow/status/dotnet010/GoalOS/docker-publish.yml)](https://github.com/dotnet010/GoalOS/actions/workflows/docker-publish.yml)
[![Release](https://img.shields.io/github/v/release/dotnet010/GoalOS)](https://github.com/dotnet010/GoalOS/releases)

> **用户只管提出目标，系统负责安全地实现它。**

GoalOS 不是聊天机器人，不是 Workflow 引擎，不是 Agent 框架。它是**面向人类目标的个人操作系统**——你只需要说出"我要什么"，系统理解、规划、执行、验证、交付。

[English](README.md)

---

## 愿景

你表述目标 → 系统理解目标 → 双方就"什么叫完成"达成共识（CompletionContract）→ 系统安全执行 → MultiLLM 验证 → 验证完成 → 交付结果。

任何不直接服务这一链路的功能都应被摒弃。

## v0.3.0 核心能力

| 能力 | 说明 |
|------|------|
| **CompletionContract** | 系统与你就"什么叫完成"建立契约。不再盲目执行 |
| **PipelineRunner** | 三原语管线：Check→Exec→Decide。Wait 为中间状态。状态从事件推导 |
| **Flow 模板** | 同一类目标每次按相同标准流程执行——结果可预测。flow 无匹配=确认流程唯一路径（禁止静默回退，R-1368） |
| **Multi-LLM 交叉验证** | 多 AI 模型（跨 Provider）独立审查产出。投票制裁决（R-844）。分歧时辩论轮次（R-860）。冷验证模式（R-858） |
| **ReviewReport + 用户决策** | 结构化审查报告——含每个 Provider 的独立意见。CLI `goalos review` 呈现（审查交互唯一呈现=CLI——R-1333）。用户决定：带反馈重试 / 接受结果 / 修改需求 |
| **验证金字塔** | auto_tests → cross_model_review → behavioral_tests。确定性验证是最终裁决 |
| **新 Session 重做** | 执行失败时：新 Session 重试 1 次 → 人工介入。取消同 Session 循环重试（语义漂移防护） |
| **PlanHash 防篡改** | SHA256(MissionGraph) 在规划时计算，执行全链路验证（R-859） |
| **Provider 健康检查** | daemon 启动时检测所有 MultiLLM Provider。不可用的自动跳过（R-861） |
| **Zero Trust 安全** | Capability Token + seccomp 沙箱（Linux）+ FD3 IPC + HMAC。每个 Action 必经 Governance 五引擎审批。治理面 UDS-only——审批族永不暴露于 TCP（R-1378/R-1322） |
| **Persona 解耦** | 系统的"声音"由你控制。Core 产中性事件，Persona 决定怎么说 |
| **诚实反馈** | 系统不伪造成功。MultiLLM 审查是概率性判断——不是确定性验证。审查面板显式标注（R-865） |
| **WAL Truth 模型** | events.jsonl=唯一逻辑真理（append+fsync 提交点）。快照投影=可丢弃滞后副作用（R-1397）。CRC32+全局 seq+哈希链完整性（R-1393/R-1453） |
| **状态代数矩阵** | 四维状态矩阵（Goal×Action×Pipeline×Approval）单一权威。非法迁移拒绝+StateMachineViolation（R-1095/R-1407/R-1343） |
| **运行可观测** | Timeline 审计、运行时不变式、Prometheus metrics、SSE 进度推送 |

## 快速开始

### 安装

从 [Releases](https://github.com/dotnet010/GoalOS/releases) 下载对应平台的发布归档：

- macOS：`goalos-darwin-arm64.tar.gz`、`goalos-darwin-amd64.tar.gz`
- Linux：`goalos-linux-amd64.tar.gz`、`goalos-linux-arm64.tar.gz`
- Windows：`goalos-windows-amd64.zip`
- 麒麟 Kylin V10 SP1：`goalos-kylin-v10-sp1-amd64.tar.gz`（外包名保留麒麟专用名；包内 daemon/CLI 名为 `goalos-daemon` 与 `goalos`；启动前请阅读[执行控制说明](#kylin-v10-sp1-execution-control)）

每个发布归档都包含 `goalos-daemon`（Windows 为 `goalos-daemon.exe`）、CLI `goalos`（Windows 为 `goalos.exe`）以及完整的 `plugins/` 目录树（`plugins/<类型>/<名称>/plugin.json` 及对应插件二进制）。Windows 插件二进制文件带 `.exe` 后缀，而 `plugin.json` 中的 `binary` 保持无后缀逻辑名（如 `./plugin-shell`）；daemon 在 Windows 自动解析 `.exe`、在非 Windows 平台解析裸名，绝不回落到无后缀同名诱饵文件。

直接解压到 `~/.goalos`，包内 `plugins/` 就会落到 daemon 默认插件根目录 `~/.goalos/plugins`：

```bash
# Linux / macOS（按实际归档名替换；麒麟用 goalos-kylin-v10-sp1-amd64.tar.gz）
mkdir -p ~/.goalos
tar xzf goalos-linux-amd64.tar.gz -C ~/.goalos
~/.goalos/goalos-daemon &
```

```powershell
# Windows PowerShell
Expand-Archive -Path goalos-windows-amd64.zip -DestinationPath "$HOME\.goalos" -Force
& "$HOME\.goalos\goalos-daemon.exe"
```

也可以先解压到任意目录，再把 `plugins/` 下的内容复制到 `~/.goalos/plugins/`，并将 `goalos-daemon` 与 `goalos` 放到 `PATH` 中。

启动自检是 fail-closed 的，且**绝不会改写 `plugin.json`**：任何插件出现 manifest 缺失/不可读/解析失败、二进制缺失或签名不匹配，都会以具体原因拒绝启动；零有效插件同样拒绝启动。遇到此类失败应重新安装匹配的发布包（或在目标系统重新构建插件并更新签名），不要手工篡改签名。自动化发布冒烟只使用本地假 OpenAI 兼容服务（绝不发送真实模型请求），绝不关闭 shell 沙箱控制。麒麟 V10 SP1 信创验收必须在麒麟物理实机完成——Ubuntu 运行或模拟车道均不能冒充麒麟证据。

### 麒麟 V10 SP1 执行控制（由管理员自行决定）

<a id="kylin-v10-sp1-execution-control"></a>

在已记录的麒麟 V10 SP1 amd64 测试机上，参考设置 `exec control=warning` 曾使 daemon 与两个插件可执行文件停留在 `kysec_wait_for_authorize`，因此该次安装运行失败。这只是该测试机的证据，不表示所有 warning 模式的麒麟机器都会阻断 GoalOS。另行验证的测试基线是 **`kylin_exectl_off_only_v1`**，**它不是系统默认设置**：只把执行控制从记录的参考值 `warning`（`kysec_exectl=2`）改为 `off`（`kysec_exectl=0`），其余已记录设置保持各自参考值。限定范围的预构建包冒烟在该基线上以两个插件通过，未打安全标签。

**如果单位、组织或安全规定禁止此调整，不要执行 `setstatus`；停止操作并联系负责的管理员或安全负责人。** 这是管理员的手工选择，不是安装器会自动执行的动作。

> **风险：** `setstatus -p` 修改的是持久化、全机范围的 KYSEC 设置，不是仅针对某个用户、某个进程或 GoalOS 的临时例外。关闭执行控制会移除 KYSEC 对不受信/新二进制的执行授权检查，并可能影响其他软件。记录中的该设置在一次重启后仍然保持。只运行可信来源的 GoalOS 产物；获授权的使用需要结束后，恢复此前获准的设置。

获得授权后，按以下步骤复现该验证基线：

```bash
# 1. 先记录当前生效值和持久化值。
/usr/sbin/getstatus
/usr/sbin/getstatus -p

# 2. 只调整执行控制；不要整体关闭 KYSEC。
sudo /usr/sbin/setstatus -f exectl off -p

# 3. 读回两个视图；两者都必须显示 "exec control : off"。
/usr/sbin/getstatus
/usr/sbin/getstatus -p
```

不要打 `security.ksip` 标签，不要关闭其他安全项，也不要把这个宿主安全设置误认为 GoalOS 治理或插件沙箱设置。其余记录字段只是与参考值一致，并不表示所有保护项都处于开启状态。

如果此前记录的值是 `warning`，需要恢复该**参考默认值**时执行：

```bash
sudo /usr/sbin/setstatus -f exectl warning -p
/usr/sbin/getstatus
/usr/sbin/getstatus -p
```

两次读回都必须显示 `exec control : warning`。这不是任意机器“原始状态”的通用恢复命令：如果此前获准的值不同，应按管理员留下的记录恢复，不能盲目选择 `warning`。exectl-off 基线的冒烟通过不保证恢复 warning 后 GoalOS 仍能运行。

### 第一个目标

```bash
# 通过 CLI
goalos "设计一个3D魔方。使用HTML/CSS创建可以旋转的3D魔方。"

# 或通过 HTTP API
curl -X POST http://localhost:18920/api/goals \
  -H "Content-Type: application/json" \
  -d '{"goal":"创建一个 CRM 系统"}'
```

### 查看 MultiLLM 审查结果

```bash
# 查看目标的审查摘要
goalos review <goal_id>

# 查看完整审查报告（含每个 AI 模型的审查意见）
goalos review <goal_id> <action_id>

# 对 FAIL/WARN 结果做出决策
goalos review <goal_id> <action_id> --retry --feedback "修复认证问题"
goalos review <goal_id> <action_id> --accept --confirm
goalos review <goal_id> <action_id> --refine "改用 argon2 替代 bcrypt"
```

### 配置

首次启动时 GoalOS 会自动生成 `~/.goalos/config/daemon.yaml`（带注释）。直接编辑：

```yaml
daemon:
  port: 18920
  autonomy_level: approve   # observe|suggest|approve|autonomous

llm:
  provider: openai
  model: qwen3.6-flash
  api_key: "sk-..."         # API Key 直接填写，不需要环境变量
  base_url: https://your-llm-api.com/v1
  tools: true
  max_tokens: 16384       # 已验证本地车道的推荐起点，建议显式配置
  plan_timeout: 600s      # 显式设置 Plan 阶段预算

# 热加载配置（无需重启 daemon）
# curl -X POST http://localhost:18920/api/system/reload
```

`tools: true` 是运维方对端点支持 Align/Analyze/Plan 标准工具调用的显式能力声明，不是自动能力探测。从旧版本升级时，主 LLM 使用 `base_url`（或 Ollama）时必须在该项下方声明 `tools: true`，配置 `multi_llm.providers[1]` 时也必须补充该能力声明，否则启动和热加载校验会拒绝配置。如果端点不支持工具调用，不应启用此开关，应改用支持标准工具调用的端点。

内存 `Default()`、缺文件加载路径与自动生成文件的 writer 均使用 `max_tokens: 16384`、`plan_timeout: 600s`；writer 从同一组 `Default()` 值渲染这些字段。已验证的本地 qwen3.8 / `num_ctx=32768` 车道推荐从 16384 / 600s 开始；这不是所有模型通用的上限，也不是时延保证。

本地 Ollama 规划车道必须通过派生模型固定模型级 `num_ctx`，不得依赖环境继承的 `OLLAMA_CONTEXT_LENGTH`，也不得认为基础模型会保留派生模型的设置。Modelfile 步骤及 262144 与 32768 的特定机器 Plan 时长对照见 [LLM 运维说明](LLM-OPERATIONS.md)。

### 多模型验证

配置多个 LLM Provider 进行并行代码审查。系统并行调用所有 Provider → VerdictCombiner 投票制裁决（R-844）。启动时自动检测 Provider 健康状态（R-861）。

```yaml
multi_llm:
  enabled: true
  debate_round: false       # R-860: 启用跨模型辩论（额外约 1.5× Token 成本）
  cold_review: false        # R-858: 验证者隔离 builder 上下文
  providers:
    - name: primary
      model: qwen3.6-flash
      api_key: "sk-..."
      base_url: https://your-llm-api.com/v1
      allowed_for: [R0,R1,R2,R3,R4,R5]
    - name: reviewer
      model: google/gemma-4-26b-a4b-it:free
      api_key: "your-openrouter-api-key"
      base_url: https://openrouter.ai/api/v1
      allowed_for: [R0,R1,R2]
```

### 交互通道

| 通道 | 场景 |
|------|------|
| **HTTP API** | 系统集成、脚本自动化 |
| **CLI** (`goalos`) | 终端用户、CI/CD |
| **Web UI** | `http://localhost:18920` — 目标仪表盘、Timeline、审查面板 |
| **Telegram Bot** | 移动端轻量交互 |

## 架构

```
用户目标 → Agent(Align→Analyze→Plan) → MissionGraph + PlanHash
         → Governance(五引擎审批) → PipelineRunner(Check→Exec→Decide)
         → Plugin Runner(seccomp沙箱, FD3 IPC) → 产出物(~/Goals/)
         → MultiLLM 验证(投票 + 辩论 + 冷验证)
         → ReviewReport → 用户决策(重试/接受/修改需求)
         → Verifier(验证金字塔) → CompletionContract 验收 → 结果交付
```

### 核心原则

1. **Plugin over Build** — 可变能力皆 Plugin。核心不变
2. **Event over Call** — 模块通过事件通信。可审计可回放
3. **File over Database** — 数据是文件。用户拥有。零外部存储依赖
4. **Projection over State** — 状态从事件推导。缓存可重建
5. **Delegate over Build** — 已有平台的不重复做
6. **One over Many** — 数据证明需要多个前只做一个
7. **Interface over Implementation** — 定义"做什么"。实现可替换
8. **User-Owned over System-Managed** — 用户拥有数据
9. **Persona Decoupled** — Core 产中性事件。Persona 是可替换渲染层
10. **Honest Feedback（诚实反馈）** — 系统真实反映状态。不伪造成功。不静默降低用户目标。用户拥有最终决策权

## API

| 方法 | 路径 | 说明 |
|------|------|------|
| POST | `/api/goals` | 创建目标 |
| GET | `/api/goals/:id` | 查询目标状态（含 MultiLLM 裁决） |
| GET | `/api/goals` | 目标列表 |
| GET | `/api/goals/:id/reviews` | MultiLLM 审查摘要列表 |
| GET | `/api/goals/:id/reviews/:action_id` | 完整审查报告（含各 Provider 意见） |
| POST | `/api/goals/:id/reviews/:action_id/decide` | 提交用户决策（accept/retry/refine） |
| POST | `/api/goals/:id/pause` | 暂停 |
| POST | `/api/goals/:id/resume` | 恢复 |
| POST | `/api/goals/:id/stop` | 终止 |
| GET | `/api/health` | 健康检查 |
| POST | `/api/system/reload` | 热加载配置 |

## 从源码构建

```bash
git clone https://github.com/dotnet010/GoalOS.git
cd GoalOS
go build -o goalos-daemon ./cmd/goalos/
go build -o goalos-cli ./cmd/goalos-cli/

# 宿主插件二进制 + fail-closed 宿主签名刷新
# （无参 go run scripts/update_plugin_signatures.go 默认 -root bin/plugins -goos <宿主>）
make build-plugins

# 含插件目录与精确最终字节签名的完整发布包 -> ./dist
make release-artifacts
# 等价直接调用 / 指定单目标构建：
# bash scripts/build_release_artifacts.sh --out dist
# bash scripts/build_release_artifacts.sh --out dist --target windows/amd64 --target linux/amd64 --target kylin
```

`internal/releasecheck` 中的发布层冒烟测试由默认关闭的 `GOALOS_RELEASE_SMOKE=1` 门禁控制：普通 `make ci` 将其记录为 `SKIP`（绝不写成 `PASS`）。CI 中 `windows-daily.yml` 的 `release-smoke-linux` 作业与 Windows 冒烟步骤显式设置 `GOALOS_RELEASE_SMOKE=1`，并禁止任何 `SKIP` 或 `FAIL`。测试统一通过 `scripts/build_release_artifacts.sh` 构建归档，只把归档内文件解压到独立 `HOME`（运行期无源码目录、PATH 中无 Go 工具链），核验恰好发现 2 个插件，并用本地假模型驱动一个必须由真实 shell 输出文件验证的目标；缺插件、零插件、坏签名三类反例则必须启动失败。

## 文档

- [用户手册](用户手册.md)

开发文档（PRD、软件架构、模块实现指南、开发·测试·验收·发布规范）、开发日志与架构会议纪要均为**内部文档，不随本仓库发布**。

## License

GPL-3.0
