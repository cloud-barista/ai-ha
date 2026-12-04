# aiops-agent

> [!NOTE]
> **Concept prototype (PoC).** It demonstrates the diagnosis approach on
> scenario files: it collects no live data and carries out no action. Its
> input, report and settings may change between releases.

The AI service HA support agent diagnoses the state of an AI service HA group
in layers (rules, then correlation, then AI inference), stopping at the first
layer that confirms the fault, and recommends an action with its
preconditions. It carries nothing out.

In the AI-MCMP architecture the HA support agent belongs to the AI-Ops
framework ([ai-ops](https://github.com/cloud-barista/ai-ops)); this prototype
is kept here, next to the AI-HA framework whose state it diagnoses.

## Status

| Area | State |
| --- | --- |
| Input: scenario files shaped like the northbound API (`HAGroupInfo`, `HAEvent`) | ✅ prototype input — live collection comes later |
| Incident, symptom signature, evidence items (no addresses, disks or system IDs) | ✅ implemented |
| Rule layer: split-brain | ✅ implemented |
| Correlation layer: primary node down, management link lost, primary service stopped | ✅ implemented |
| AI inference: cause scope, structured output, validation (structure, scope, evidence), timeout | ✅ implemented — two service-level fault types |
| Severity, recommended action, preconditions, held action | ✅ implemented |
| Record of each diagnosis (`incidents.jsonl`) | ✅ implemented — to be replaced by the framework's incident archive |
| Alarms, approval requests, carrying out an action | ❌ not in the prototype |

## Build

```sh
make build            # bin/aiops-agent, with the other binaries
```

## Configure

Every setting is an `AIOPS_*` variable; [conf/template-aiops.env](../conf/template-aiops.env)
lists them. Nothing names a server or a model by default: without
`AIOPS_LLM_BASE_URL` the AI inference layer is off and the rule and
correlation layers still diagnose.

To use an LLM, copy the template **outside the repository** (it names your
server) and fill in at least these:

```sh
AIOPS_LLM_BASE_URL=http://<server>:<port>/v1   # any OpenAI-compatible Chat Completions server
AIOPS_LLM_MODEL=<model ID>                       # as GET <base>/models lists it
# vLLM or SGLang serving a thinking model, to answer without thinking first:
AIOPS_LLM_EXTRA_BODY='{"chat_template_kwargs":{"enable_thinking":false}}'
```

Then check the server before diagnosing with it:

```sh
set -a; . ~/aiops.env; set +a
bin/aiops-agent llm check
```

`llm check` says whether the address is in your network, whether the server
lists the model, and how one small call asking for structured output comes
back: how long it took, whether the model thought first, and whether the
answer was in shape. It suggests what to change when the server refuses
`response_format` (`AIOPS_LLM_OUTPUT=json_object` or `none`) or the model
thinks first (`AIOPS_LLM_EXTRA_BODY`). It sends no diagnosis data.

## Demo

`make demo` builds the binaries and diagnoses the four scenarios in
[scenarios/](scenarios) in order, printing each report and then a summary.
`AIOPS_ENV` names your settings file; `ARGS` go to `aiops-agent diagnose`.
It also writes the run as one HTML page, `out/demo/report.html`: the layers'
counts, the summary table and each incident, in light or dark to match the
browser, with nothing to fetch, so it opens from disk or passes around as a
file. Records go to `out/demo/incidents.jsonl`. git ignores `out/`.

```sh
make demo AIOPS_ENV=~/aiops.env
```

The summary at the end, from a run against vLLM serving a 9B model with
thinking off (the times vary):

```text
━━ 요약 · 4건
  S1 split-brain     규칙 판정 · LLM 0회 · 27µs · 긴급 · 운영자 조사 — 자동 조치 금지
  S2 운영 노드 정지  상관 판정 · LLM 0회 · 20µs · 긴급 · 대기 환경 전환 — 운영자 승인 필요
  S3 관리망 단절     상관 판정 · LLM 0회 · 14µs · 경고 · 운영자 조사 — 전환 대상 아님
  S4 API 오류·지연   AI 추론 · LLM 1회 · 5.458s · 경고 · 운영자 조사 · 원인 후보 3개, 1순위 장치 메모리 부족 (0.90) · 근거 검증 통과 · 요약 경고 2건
  규칙 판정 1건 · 상관 판정 2건 · AI 추론 1건 · LLM 1회 5.457s · 전체 5.458s
```

Open `out/demo/report.html` in a browser, or follow the terminal report. What
the four scenarios show, in order:

1. **Most faults need no LLM.** S1 to S3 are confirmed by the rule and
   correlation tables at once: no inference cost or delay, and the same input
   gives the same result.
2. **The same symptom, two conclusions.** In S2 and S3 the framework has lost
   the primary's reports and holds the group in `failover_pending` both times.
   The agent tells them apart by what the standby sees: in S2 the standby has
   lost its replication peer too, so it recommends failover; in S3 the standby
   still replicates with a primary that is up, so it does not. S2's report
   shows the failover's preconditions, met or not, and the `aiha-framework ha
   failover` command an operator would run after approving. The agent runs
   nothing.
3. **Only what the tables cannot confirm goes to the LLM.** S4's 503 from a
   running service fits no table. The model ranks the causes in the fault
   type's scope, citing evidence items by ID and value. Every cited item is
   checked against the input before the result is used; the report's 검증 line
   shows the structure, scope and evidence checks. S4 stays a warning: the
   framework's verdict is `error`, and inference does not lower it. The
   model's own summary mixes in a Japanese spelling and suggests a failover;
   the 요약 경고 lines point both out, and what the agent recommends is still
   the checked action code.
4. **A failed inference leaves the diagnosis standing.** Run it again with a
   timeout the model cannot meet, or with the layer off:

   ```sh
   make demo AIOPS_ENV=~/aiops.env ARGS="--llm-timeout 1s"
   make demo AIOPS_ENV=~/aiops.env ARGS=--no-llm
   ```

   S4 ends as "AI 추론 미완료 (시간 초과)" or "(꺼짐)", at the severity the
   framework's verdict implies; S1 to S3 do not change. A rejected answer ends
   the same way as "(결과 기각)" with the failed check; the tests show one,
   since a working model rarely gives it:
   `go test ./aiops-agent/cmd -run TestRejectedAnswer -v`.
5. **Where the model runs is checked.** `llm check` shows whether the server
   is on a loopback, private or link-local address; `diagnose` warns when it
   is not, or when that cannot be told, and sends the request all the same.
   The agent owns no model: it calls the endpoint it is given.

## Scenarios

| File | Scenario | Confirmed by | Result |
| --- | --- | --- | --- |
| `s1-split-brain.json` | Both nodes primary | rule | critical · investigate, no automatic action |
| `s2-primary-down.json` | Primary silent; the standby lost its peer | correlation | critical · failover, operator approval |
| `s3-mgmt-link-lost.json` | Primary silent; the standby still replicates with it | correlation | warning · investigate, not a failover case |
| `s4-api-degraded.json` | Health API 503 from a running service | AI inference | warning (the verdict's; the fault type alone is caution) · ranked causes with evidence |

The scenarios follow the northbound API's response shapes. Two things differ:
reasons carry a code, severity and node (the northbound `HAGroupInfo.Reasons`
holds messages only), and S4 adds `observations` (GPU memory use, uptime,
restarts) that today's health reports do not collect. Both are prototype input
and marked so in the report.

## Commands

| Command | Does |
| --- | --- |
| `diagnose <scenario.json>...` | Diagnose each scenario, print the report (`--format text` or `json`) and append each incident to `incidents.jsonl` in `--out` (default `AIOPS_OUT_DIR`, `out`). `--html <file>` also writes the run as one HTML page. `--no-llm` turns the AI inference layer off for the run |
| `llm check` | Check the configured LLM server, as above |
| `version` | Print the version |

`--llm-base-url`, `--llm-model`, `--llm-output` and `--llm-timeout` take the
place of their `AIOPS_LLM_*` variables for one run; `--log-level debug` also
logs a rejected answer in full.

## Limits of the prototype

- Scenario files stand in for live collection, one scenario per incident.
- The AI inference layer covers two fault types (API errors and slowness, a
  stopped primary service). Faults that lead to a failover stay with the
  deterministic layers.
- The model's summary is shown as written and never rejects an answer. A
  small model may mix in Chinese characters or suggest a step outside the
  recommended action; the report warns of both (요약 경고), and what the agent
  recommends is the action code, which is checked. The out-of-scope check
  goes by words, so a sentence advising against a failover or restart is
  flagged too.
- With `AIOPS_LLM_OUTPUT=json_object` or `none` the answer is checked the
  same way, but a model not held to the schema tends to write more: in our
  measurement, twice the tokens and time of `json_schema`.

## Layout

```
aiops-agent/            CLI (cobra): diagnose / llm check / version
  cmd/                  report (Korean, for operators; text and an HTML page),
                        record file, llm check
  scenarios/            S1 to S4
pkg/aiops/
  config/               AIOPS_* settings (viper), command-line overrides
  diag/                 scenario → incident and evidence; rule, correlation and
                        AI inference layers; severity, action, preconditions
  llm/                  OpenAI-compatible client: timeout, thinking and fence
                        removal, model list, address check
conf/template-aiops.env settings template
```
