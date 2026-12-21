# LLM Operations

> **Scope:** operational guidance for the tool-calling migration; not release-ready. Canonical FT-1, complete CI, and release approval remain separate decisions.

## 1. Declare tool calling and planning budgets explicitly

A primary LLM that uses a real `base_url`, an Ollama provider, or the planning fallback at `multi_llm.providers[1]` must explicitly declare standard tool-calling support. Put the declaration directly below the primary `base_url`:

```yaml
llm:
  provider: ollama
  model: goalos-qwen38-ctx32768
  api_key: ""
  base_url: http://127.0.0.1:11434/v1
  tools: true
  max_tokens: 16384
  plan_timeout: 600s
```

`tools: true` is an operator capability declaration, not an automatic probe. Startup and reload are fail-closed when a real planning provider lacks this declaration. Do not enable it for an endpoint that cannot produce standard tool calls.

### Defaults versus the recommended local starting point

| Configuration path | `max_tokens` | `plan_timeout` | Meaning |
|---|---:|---:|---|
| `Default()` and loading when the file is absent | 16384 | 600s | Current in-memory defaults |
| `WriteDefault()` after the single-source alignment | 16384 | 600s | Rendered from the same `Default()` values |
| Recommended starting point for the validated local qwen3.8 / `num_ctx=32768` lane | 16384, written explicitly | 600s, written explicitly | Operational recommendation, not a universal model limit or a guarantee |

`WriteDefault()` renders both fields from `Default()`, and the round-trip test checks the generated YAML through the real loader. Keep both fields explicit in managed configurations. `plan_timeout` is the Plan-stage budget; it does not remove an HTTP client's independent POST timeout.

## 2. Pin `num_ctx` with a derived Ollama model

For the local Ollama planning lane, a fixed model-level `num_ctx` is **required configuration**. Do not rely on an inherited `OLLAMA_CONTEXT_LENGTH`, and do not switch back to the base model while assuming that the derived context remains active.

1. Create a file named `Modelfile` with the following contents:

   ```text
   FROM qwen3.8:latest
   PARAMETER num_ctx 32768
   ```

2. Create a separately named derived model:

   ```bash
   ollama create goalos-qwen38-ctx32768 -f ./Modelfile
   ollama show goalos-qwen38-ctx32768
   ```

3. Select `goalos-qwen38-ctx32768` in `llm.model`, retain `tools: true`, and set `max_tokens` / `plan_timeout` explicitly as shown above.
4. After the model is loaded, inspect `ollama ps` and record the actual model, `CONTEXT`, size, and processor residency. The expected context for this example is 32768. A model name alone is not evidence that the effective context is correct.

The value 32768 is the validated starting point for the machine sample below, not a universal optimum. Larger contexts increase memory pressure and can change processor residency and Plan latency.

## 3. Plan wall-clock comparison: 262144 versus 32768

These are **single-run samples from one Windows 11 machine with an RTX 5090 Laptop GPU (24 GB class), using qwen3.8 on 2026-11-17**. They are not statistical benchmarks and do not predict other hardware, models, prompts, or Ollama versions.

| Effective `num_ctx` | Measurement and run | Plan wall clock | Result |
|---:|---|---:|---|
| 262144 | Base qwen3.8 long-Plan late response; 9059 completion tokens | 862.025371s | The production 600s deadline had already expired. The late response had `finish_reason=stop`, zero tool calls, and was not consumed by production. Observed residency field: `56%/44% CPU/GPU`. |
| 32768 | Derived model, production-equivalent Plan; 11235 completion tokens | 132.68s | Returned a standard `plan_goal`; production parse and `MissionGraph.validate` passed. Observed 17 GB residency and 100% GPU. |
| 32768 | Derived model, independent real-Plan direct replay; 11633 completion tokens | 141.937s | HTTP 200, one standard `plan_goal`, independent request-schema and graph-reference checks passed. This is a separate run from the 132.68s production-equivalent sample. |

The 262144 and 32768 rows above are diagnostic samples, not a controlled same-request benchmark. The two 32768 timings are intentionally not averaged. Short health-probe `eval_count/eval_duration` throughput is also a different metric and must not be substituted for Plan wall clock.

Evidence: `GoalOS/tmp/v036-ollama-planfix-20261117/experiments-summary.json` and `开发文档/移植Pi LLM层到Go/验收报告-roundOllamaPlanFix-20261117.md`.

## 4. Verification boundary

The **specified LLM-layer checks passed** for the cited evidence: the 32768 production-equivalent Align/Plan path produced standard tool calls, production parse accepted the Plan, MissionGraph validation passed, and the offline truncation faux suite passed all six subcases. These results do not restore a Content success fallback and do not make unexecuted layers PASS.

The canonical FT-1 run nevertheless **did not pass**. Five independent failure classes remain:

1. Synchronous goal creation and the legacy runner's self-selected 10-second POST timeout conflict with real Plan latency.
2. `browser.open` is advertised but no installed plugin provides that capability.
3. Scheduler and GoalRunner/PipelineRunner can disagree about the terminal state, with duplicate node selection and late-subscriber waiting.
4. The API status projection can regress to “正在分析目标” and report `actions_done=0` after execution.
5. The production StateStore/WAL `Append` path is not wired; the observed run had no `events.jsonl` and `last_applied_seq=0`.

Accordingly, this operations note must not be read as FT-1 PASS, full CI PASS, or release readiness. Those require separate fixes, execution, and approval.
