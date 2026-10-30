# Codex transcript indexing

This document explains how Codex stores assistant history on disk and how
`membot` discovers, parses, and indexes it. It is written for agents working on
the indexer, query layer, or MCP tools.

## Where Codex stores data

Codex keeps durable CLI and Desktop transcripts under the user's home directory:

```text
~/.codex/
├── sessions/                         # indexed
│   └── YYYY/MM/DD/
│       └── rollout-<created>-<thread id>.jsonl
├── archived_sessions/                # indexed (also when sessions/ is absent)
├── state_5.sqlite                    # optional metadata enrichment
├── session_index.jsonl               # optional metadata enrichment
└── ...                               # settings/cache/runtime data ignored
```

**Default root:** `CODEX_HOME` when set, otherwise `~/.codex`
(`codex.DefaultRoot()`).

The `membot index codex` command uses this default root. To index a custom
Codex root, use `membot index all --codex-root /path/to/.codex`.

`~/Library/Application Support/Codex` is Desktop UI/runtime profile state. It
contains app diagnostics, profile data, caches, and telemetry-related state, not
the durable chat transcript source. The indexer intentionally does not read it.

### Installed desktop identity (validated 2026-10-30)

On the validation Mac, `/Applications/ChatGPT.app` identifies itself as
`com.openai.codex`, display name **ChatGPT**, version `26.1007.21159` (build
`20052`). Its bundled CLI reports `0.162.0-alpha.17.2`. This particular renamed
Codex desktop app uses `~/.codex`: 99 rollout headers identify their originator
as `Codex Desktop`, and the app bundle resolves `CODEX_HOME` with a `.codex`
fallback. Do not infer compatibility with the separate `com.openai.chat` app
from the display name. Its group container was inaccessible during validation.

`thread_history_1.sqlite` contains projected turns/items, while the corresponding
JSONL files retain the response items used here. `event_msg.item_completed`
contains UI projections and must not be indexed again as duplicate messages.
App-specific inter-agent `response_item.agent_message` records are not ordinary
user/assistant messages and remain excluded.

## Transcript file layout

Transcripts live below `sessions/YYYY/MM/DD/` as JSONL files:

```text
sessions/
└── 2026/06/04/
    └── rollout-2026-06-04T10-20-30-<thread id>.jsonl
```

Conventions:

- **Conversation ID** = thread id from JSONL metadata, otherwise the rollout
  filename suffix after the created timestamp.
- Date folders are chronological storage only. They are not project folders.
- **Project** = the thread working directory (`cwd`) from metadata.
- Both timestamp forms (with and without `Z`) are supported. Current upstream
  filenames can also append `_<rollout id>` after the thread id.

## Metadata enrichment

The indexer builds conversation metadata in this order:

1. `state_5.sqlite.threads` by thread id: `title`, `cwd`.
2. `session_index.jsonl` by thread id: `thread_name`/`title`, `cwd`.
3. JSONL metadata events: `session_meta.payload.cwd`,
   `turn_context.payload.cwd`, and thread/session ids.
4. First user message as a title fallback.
5. Source file modification time as a timestamp fallback.

Project mapping:

| Codex concept | DB mapping |
| --- | --- |
| rollout JSONL path | `source_files.path` |
| thread id | `conversations.external_id` |
| thread title / first prompt | `conversations.title` |
| event timestamps | `conversations.started_at`, `conversations.ended_at` |
| `cwd` | `projects.canonical_path` |
| slug from `cwd` | `projects.slug` |
| basename of `cwd` | `projects.name` |

## Parsed content

The parser (`codex-jsonl-v2`) keeps human-useful transcript content:

- User prompts from `event_msg` payloads with `type=user_message`.
- User and assistant `response_item` messages where `item.type=message`.
- Assistant-visible response text from message content blocks.
- `function_call` and `custom_tool_call` records in `tool_calls`. Function
  arguments are decoded from their on-disk JSON string; custom-tool free-form
  input remains a JSON string. Arguments are not searchable message text.
- Legacy bare message/function-call items and bare session metadata headers.

The parser skips prompt/runtime noise:

- `session_meta.payload.base_instructions`.
- `response_item` messages with role `developer` or `system`.
- `turn_context` as searchable text.
- encrypted reasoning, token counters, telemetry, Sentry/app events, and other
  runtime-only events.
- `event_msg.agent_message`, because it can mirror assistant
  `response_item.message` records.

Raw JSON is preserved on indexed messages and blocks where useful, but
system/developer/base instructions are not made searchable.

## How membot indexes transcripts

Entry point: `codex.Index(ctx, store, Options{Root})`.

CLI: `membot index codex [--reindex]`.

```text
discover(root)
  -> walk sessions/ and archived_sessions/ for rollout-*.jsonl
  -> read optional state_5.sqlite and session_index.jsonl metadata
  -> for each file: indexTranscript (skip if unchanged)
       -> parse JSONL lines and metadata
       -> map cwd to project
       -> upsert source_file and conversation
       -> upsert user/assistant messages and message blocks
       -> create tool_calls for function_call and custom_tool_call items
       -> record parse_errors for bad lines
```

### Incremental indexing

A transcript is skipped when an existing `source_files` row matches:

- Same `source_id` + absolute path.
- Same `size_bytes`, `mtime_unix` (the fast path does not recompute SHA-256).
- Same `parser_version` (`codex-jsonl-v2`).

On a parser-version change, the file's previous message/block/tool-call output
is replaced transactionally and its conversation identity corrected in place.
This allows upgrading v1 indexes without rebuilding unrelated sources.
Metadata-only title/cwd changes do not refresh an otherwise unchanged rollout.

`--reindex` deletes the entire SQLite database and rebuilds from scratch.

### Validation and limits

Read-only source inspection and disposable destination DBs covered all 140
local rollouts (latest modified 2026-10-09), comparing each indexed raw line,
text, role, function/custom tool name and arguments against the source. Results:

| | v1 | v2 |
| --- | ---: | ---: |
| Conversations | 140 | 140 |
| Messages (including tool-call records) | 6,129 | 7,522 |
| Function/custom tool calls | 2,949 | 4,310 |
| Parse errors | 0 | 0 |

All 129 available state metadata records matched indexed title/cwd. Synthetic
fixtures cover archived-only roots, incremental appended messages, parser
upgrades, mirror exclusion and custom input. No real archived sessions existed.
No real chat storage or default membot DB was modified.

The npm CLI package installed separately (`0.128.0`) could not launch because
its platform binary was missing; the bundled desktop CLI did launch for version
inspection. No new conversation was created for validation.

This is text/function/custom-call history support, not complete rendering of
all Codex UI items. Native web search, tool search, image generation, tool
outputs, attachments and encrypted reasoning are not imported as tool calls.
Current upstream also supports compressed rollouts, which this JSONL discovery
does not read; none were present locally. Future storage versions and histories
outside the selected root require separate validation.

Upstream storage references:
[directory constants](https://github.com/openai/codex/blob/main/codex-rs/rollout/src/lib.rs),
[rollout filenames](https://github.com/openai/codex/blob/main/codex-rs/rollout/src/rollout_file_name.rs).

## Code map

| File | Responsibility |
| --- | --- |
| `internal/indexer/codex/indexer.go` | Discovery, metadata enrichment, parsing, indexing |
| `internal/indexer/codex/indexer_test.go` | Rollout ID, metadata, exclusion, and tool-call tests |

Key constants in `indexer.go`:

```go
sourceKind    = "codex"
parserVersion = "codex-jsonl-v2"
```
