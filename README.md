# GoalOS — A Personal Goal Execution Operating System

[![Build & Release](https://img.shields.io/github/actions/workflow/status/dotnet010/GoalOS/docker-publish.yml)](https://github.com/dotnet010/GoalOS/actions/workflows/docker-publish.yml)
[![Release](https://img.shields.io/github/v/release/dotnet010/GoalOS)](https://github.com/dotnet010/GoalOS/releases)

> **You state the goal. The system delivers it — safely.**

GoalOS is not a chatbot, not a workflow engine, not an agent framework. It is a **personal operating system for goal execution**. You say what you want — the system understands, plans, executes, verifies, and delivers.

[中文文档](README_zh.md)

---

## Vision

You state your goal → The system understands → You agree on "what done means" (CompletionContract) → The system executes safely → Multi-LLM verification → Verified → Delivered.

Any feature that does not directly serve this chain should be removed.

## v0.3.0 Core Capabilities

| Capability | Description |
|------------|-------------|
| **CompletionContract** | System establishes a contract with you on "what done means" before execution begins |
| **PipelineRunner** | 3-primitive pipeline: Check→Exec→Decide. Wait is intermediate state. State projected from events |
| **Flow Templates** | Same goal type follows the same standard process — predictable results. Unknown flow → confirmation flow only (no silent fallback, R-1368) |
| **Multi-LLM Verification** | Multiple AI models (cross-Provider) independently review output. Voting-based verdict (R-844). Debate round on divergence (R-860). Cold review mode (R-858) |
| **ReviewReport + User Decision** | Structured review reports with per-Provider reasoning. CLI `goalos review` (reviews are CLI-only — R-1333). User decides: retry / accept / refine |
| **Verification Pyramid** | auto_tests → cross_model_review → behavioral_tests. Deterministic verification is the final authority |
| **New Session Redo** | On failure: fresh session retry (1×) → human handoff. No same-session retry loop (Semantic Drift protection) |
| **PlanHash Tamper Detection** | SHA256(MissionGraph) computed at plan time, verified throughout execution (R-859) |
| **Provider Health Check** | All MultiLLM providers tested at daemon startup. Unhealthy providers auto-skipped (R-861) |
| **Zero Trust Security** | Capability Token + seccomp sandbox (Linux) + FD3 IPC + HMAC. Every Action passes through Governance. Governance face UDS-only — approvals family never exposed over TCP (R-1378/R-1322) |
| **Persona Decoupled** | The system's "voice" is under your control. Core produces neutral events; Persona controls how it speaks |
| **Honest Feedback** | System never fakes success. MultiLLM review is probabilistic — not deterministic verification. Review report shows this disclosure (R-865) |
| **WAL Truth Model** | events.jsonl = single logical truth (append + fsync commit point). Snapshot projections are discardable lagging side-effects (R-1397). CRC32 + global seq + hash chain integrity (R-1393/R-1453) |
| **State Algebra Matrix** | Four-dimensional state matrix (Goal×Action×Pipeline×Approval) as single authority. Illegal transitions rejected + StateMachineViolation (R-1095/R-1407/R-1343) |
| **Runtime Observability** | Audit timeline, runtime invariants, Prometheus metrics, SSE progress streaming |

## Quick Start

### Install

Download the archive for your platform from [Releases](https://github.com/dotnet010/GoalOS/releases):

- macOS: `goalos-darwin-arm64.tar.gz`, `goalos-darwin-amd64.tar.gz`
- Linux: `goalos-linux-amd64.tar.gz`, `goalos-linux-arm64.tar.gz`
- Windows: `goalos-windows-amd64.zip`
- Kylin Kylin V10 SP1: `goalos-kylin-v10-sp1-amd64.tar.gz` (outer archive name stays Kylin-specific; inner daemon/CLI are `goalos-daemon` and `goalos`; read the [execution-control guidance](#kylin-v10-sp1-execution-control) before launching)

Every release archive contains `goalos-daemon` (`goalos-daemon.exe` on Windows), the CLI `goalos` (`goalos.exe` on Windows), and the complete `plugins/` tree (`plugins/<type>/<name>/plugin.json` plus its plugin binary). Windows plugin binaries on disk end in `.exe`, while `plugin.json` keeps an extensionless logical `binary` (for example `./plugin-shell`); the daemon resolves `.exe` on Windows and bare names on non-Windows platforms and never falls back to an extensionless lookalike file.

Extract directly into `~/.goalos` so packaged `plugins/` land in the daemon's default plugin root `~/.goalos/plugins`:

```bash
# Linux / macOS (substitute your archive name; Kylin: goalos-kylin-v10-sp1-amd64.tar.gz)
mkdir -p ~/.goalos
tar xzf goalos-linux-amd64.tar.gz -C ~/.goalos
~/.goalos/goalos-daemon &
```

```powershell
# Windows PowerShell
Expand-Archive -Path goalos-windows-amd64.zip -DestinationPath "$HOME\.goalos" -Force
& "$HOME\.goalos\goalos-daemon.exe"
```

Alternatively, extract the archive anywhere and copy its `plugins/` contents into `~/.goalos/plugins/` while placing `goalos-daemon` and `goalos` on your `PATH`.

Startup self-check is fail-closed and **never rewrites `plugin.json`**: any plugin with a missing/unreadable/corrupt manifest, missing binary, or signature mismatch fails startup with a specific reason, and zero valid plugins also abort startup. Reinstall a matching release archive (or rebuild plugins and update their signatures on the target OS) instead of editing signatures by hand. Automated release smoke tests use only a local fake OpenAI-compatible server (never a real model request) and never disable shell sandbox controls. Kylin V10 SP1 acceptance must be verified on a physical Kylin machine — Ubuntu runs or simulated lanes do not count as Kylin evidence.

### Kylin V10 SP1 execution control (manual administrative choice)

<a id="kylin-v10-sp1-execution-control"></a>

On the recorded Kylin V10 SP1 amd64 test host, the reference `exec control=warning` setting left the daemon and both plugin executables waiting in `kysec_wait_for_authorize`, so that installation run failed. This is evidence from that host, not a claim that every Kylin host in warning mode blocks GoalOS. The separately validated test baseline is **`kylin_exectl_off_only_v1`**, and **it is not the system default**: only execution control changes from the recorded reference `warning` (`kysec_exectl=2`) to `off` (`kysec_exectl=0`); the other recorded settings stay at their reference values. The scoped prebuilt-archive smoke passed under that baseline with two plugins and no security labels applied.

**Do not run `setstatus` if your unit, organization, or security policy prohibits this change. Stop and ask the responsible administrator or security owner.** This is a manual administrative choice, not an installer action.

> **Risk:** `setstatus -p` changes a persistent, host-wide KYSEC setting; it is not a per-user, per-process, or temporary GoalOS exception. Turning execution control off removes KYSEC execution authorization checks for untrusted/new binaries and can affect other software. It persisted across one reboot in the recorded test. Use only trusted GoalOS artifacts, and restore the prior authorized setting when the approved need ends.

To reproduce the validated baseline after obtaining authorization:

```bash
# 1. Record the active and persistent settings first.
/usr/sbin/getstatus
/usr/sbin/getstatus -p

# 2. Change only execution control. Do not disable KYSEC as a whole.
sudo /usr/sbin/setstatus -f exectl off -p

# 3. Read both views back; both must report "exec control : off".
/usr/sbin/getstatus
/usr/sbin/getstatus -p
```

Do not apply `security.ksip` labels, disable any other security item, or treat this host setting as a GoalOS governance or plugin-sandbox setting. Other recorded fields are unchanged from the reference; that does not mean every protection is enabled.

To restore the **recorded reference value** when its previous value was `warning`:

```bash
sudo /usr/sbin/setstatus -f exectl warning -p
/usr/sbin/getstatus
/usr/sbin/getstatus -p
```

Both readbacks must report `exec control : warning`. This command is not a universal restore of an arbitrary host's original state: if the prior authorized value differed, follow your administrator's record instead of blindly selecting `warning`. GoalOS execution after restoring warning mode is not promised by the exectl-off smoke result.

### Your First Goal

```bash
# Via CLI
goalos "Design a 3D rotating Rubik's Cube in HTML/CSS"

# Via HTTP API
curl -X POST http://localhost:18920/api/goals \
  -H "Content-Type: application/json" \
  -d '{"goal":"Build a CRM system"}'
```

### Review MultiLLM Verification

```bash
# View review summary for a goal
goalos review <goal_id>

# View full review report with per-Provider reasoning
goalos review <goal_id> <action_id>

# Make a decision on FAIL/WARN verdict
goalos review <goal_id> <action_id> --retry --feedback "fix the auth issue"
goalos review <goal_id> <action_id> --accept --confirm
goalos review <goal_id> <action_id> --refine "use argon2 instead of bcrypt"
```

### Configuration

On first startup, GoalOS auto-generates `~/.goalos/config/daemon.yaml` with comments. Edit it:

```yaml
daemon:
  port: 18920
  autonomy_level: approve   # observe|suggest|approve|autonomous

llm:
  provider: openai
  model: qwen3.6-flash
  api_key: "sk-..."         # API key directly in config
  base_url: https://your-llm-api.com/v1
  tools: true
  max_tokens: 16384       # Explicit recommended starting point for the validated local lane
  plan_timeout: 600s      # Explicit Plan-stage budget

# Hot-reload — no daemon restart needed
# curl -X POST http://localhost:18920/api/system/reload
```

`tools: true` explicitly declares that the configured endpoint supports standard tool calling for Align/Analyze/Plan; it is not an automatic capability probe. When upgrading from an earlier release, add it immediately below `base_url` for a primary LLM using `base_url` (or Ollama) and for `multi_llm.providers[1]`. Otherwise startup and reload validation reject the configuration. If the endpoint does not support tools, leave this disabled and use a tool-capable endpoint instead.

The in-memory `Default()`, missing-file load path, and generated-file writer use `max_tokens: 16384` and `plan_timeout: 600s`. The writer renders these fields from the same `Default()` values. For the validated local qwen3.8 / `num_ctx=32768` lane, the recommended starting point is 16384 / 600s, not a universal model limit or a latency guarantee.

For local Ollama planning, a fixed model-level `num_ctx` in a derived model is required; do not rely on an ambient `OLLAMA_CONTEXT_LENGTH` or assume that the base model retains a derived setting. See [LLM Operations](LLM-OPERATIONS.md) for the Modelfile steps and the machine-specific 262144 versus 32768 Plan timings.

### Multi-Model Verification

Configure multiple LLM providers for parallel code review. System calls all providers in parallel → VerdictCombiner merges results with voting (R-844). Provider health checked at startup (R-861).

```yaml
multi_llm:
  enabled: true
  debate_round: false        # R-860: enable cross-model debate (adds ~1.5x token cost)
  cold_review: false         # R-858: isolate verifier from builder context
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

### Interaction Channels

| Channel | Use Case |
|---------|----------|
| **HTTP API** | System integration, scripting, automation |
| **CLI** (`goalos`) | Terminal users, CI/CD |
| **Web UI** | `http://localhost:18920` — goal dashboard, timeline, review panel |
| **Telegram Bot** | Mobile lightweight interaction |

## Architecture

```
User Goal → Agent(Align→Analyze→Plan) → MissionGraph + PlanHash
          → Governance(5-engine approval) → PipelineRunner(Check→Exec→Decide)
          → Plugin Runner(seccomp sandbox, FD3 IPC) → Artifacts(~/Goals/)
          → MultiLLM Verification(voting + debate + cold review)
          → ReviewReport → User Decision(retry/accept/refine)
          → Verifier(verification pyramid) → CompletionContract → Delivered
```

### Core Principles

1. **Plugin over Build** — All variable capabilities are Plugins. The core never changes
2. **Event over Call** — Modules communicate via events. Auditable and replayable
3. **File over Database** — Data is files. User-owned. Zero external storage dependencies
4. **Projection over State** — State is derived from events. Caches are rebuildable
5. **Delegate over Build** — Don't rebuild what platforms already do (messaging, keychain, notifications)
6. **One over Many** — Use one until data proves you need more
7. **Interface over Implementation** — Define "what", not "how". Implementations are replaceable
8. **User-Owned over System-Managed** — Data belongs to the user. Summaries in file frontmatter
9. **Persona Decoupled** — Core produces neutral events. Persona is a replaceable rendering layer
10. **Honest Feedback** — System truthfully reflects state. Never fakes success. Never silently downgrades user goals. User has final decision authority

## API Reference

| Method | Path | Description |
|--------|------|-------------|
| POST | `/api/goals` | Create a goal |
| GET | `/api/goals/:id` | Get goal status (includes MultiLLM verdict) |
| GET | `/api/goals` | List all goals |
| GET | `/api/goals/:id/reviews` | List MultiLLM review summaries |
| GET | `/api/goals/:id/reviews/:action_id` | Get full review report (per-Provider reasoning) |
| POST | `/api/goals/:id/reviews/:action_id/decide` | Submit user decision (accept/retry/refine) |
| POST | `/api/goals/:id/pause` | Pause a goal |
| POST | `/api/goals/:id/resume` | Resume a goal |
| POST | `/api/goals/:id/stop` | Stop a goal |
| GET | `/api/health` | Health check |
| POST | `/api/system/reload` | Hot-reload config |

## Build from Source

```bash
git clone https://github.com/dotnet010/GoalOS.git
cd GoalOS
go build -o goalos-daemon ./cmd/goalos/
go build -o goalos-cli ./cmd/goalos-cli/

# Host plugin binaries + fail-closed host signature refresh
# (go run scripts/update_plugin_signatures.go with no flags defaults to -root bin/plugins -goos <host>)
make build-plugins

# Complete release archives with staged plugins and exact final-byte signatures -> ./dist
make release-artifacts
# Equivalent direct invocation / single-target build:
# bash scripts/build_release_artifacts.sh --out dist
# bash scripts/build_release_artifacts.sh --out dist --target windows/amd64 --target linux/amd64 --target kylin
```

Release-layer smoke tests in `internal/releasecheck` are gated by `GOALOS_RELEASE_SMOKE=1` (default off): ordinary `make ci` records `SKIP` for them (never `PASS`). CI release smoke lanes in `windows-daily.yml` (`release-smoke-linux` plus the Windows smoke steps) set `GOALOS_RELEASE_SMOKE=1` and fail on any `SKIP` or `FAIL`. They build packages through `scripts/build_release_artifacts.sh`, extract only packaged files into an isolated `HOME` with no source checkout or Go toolchain on `PATH`, check exactly 2 discovered plugins, and drive one fake-model goal that must produce a real shell output file; missing-plugin, zero-plugin, and bad-signature cases must fail daemon startup.

## Documentation

- [User Manual (Chinese)](用户手册.md)

Internal design documents (PRD, architecture, module guide, dev/test/release specs, dev log, meeting minutes) are **not published with this repository**.

## License

GPL-3.0
