<p align="center">
  <img src=".github/static/banner.png" alt="Membot Banner">
</p>

# Membot

`membot` automatically indexes your AI history, so future agents can recall past decisions, fixes, files,
and tool calls through the CLI or MCP.

Give it a try and boost your clankers 🤖!

## Highlights

- [x] Claude Code, Codex, Cursor, and OpenCode are supported
- [x] Automatic background indexing on MacOS, including tool calls
- [x] Query by keyword, agent, time or related files
- [x] Use as CLI or add it as MCP to any tool
- [x] Local storage, works fully offline.

## Examples

<img src=".github/static/example-01.png" alt="Example 01">
<img src=".github/static/example-02.png" alt="Example 02">


## Install

Install with Go:

```bash
go install github.com/swift1337/membot/cmd/membot@latest

# index all chats
membot index all

# install the background service for auto-indexing
membot service install
```

By default, `membot` creates a SQLite database at `~/.membot/membot.db`.

## Quickstart

Search your memory:

```sh
membot query "sqlite migration" --text
membot query '(sqlite OR sqlc) AND migration' --project membot --text
membot query "debug CI" --agent cursor --since 1w --limit 10 --text
```

Find conversations that touched a file:

```sh
membot query files internal/mcp/tools.go --project acme --text
```

List projects and index stats:

```sh
membot query projects --text
membot index stats
```

Keep the index fresh on macOS or Debian/Ubuntu Linux:

```sh
membot service install
membot service status
```

## CLI Examples

Index one source:

```sh
membot index cursor
membot index claude
membot index codex
membot index opencode
```

Index custom roots:

```sh
membot index all \
  --cursor-root ~/.cursor/projects \
  --claude-root ~/.claude \
  --codex-root ~/.codex \
  --opencode-root ~/.local/share/opencode
```

Cursor indexing reads JSONL exports and automatically adds Desktop-only chats
from the installed app's local SQLite store. JSONL exports take precedence on
overlap. Use `--cursor-desktop-root /path/to/Cursor/User` with `index cursor`
or `index all` to override the Desktop location.
Claude Code transcripts are read from `~/.claude/projects/**/*.jsonl`, or
`$CLAUDE_CONFIG_DIR/projects/**/*.jsonl` when configured.
Codex CLI and Codex-based desktop history (including the renamed ChatGPT app)
is read from `sessions/` and `archived_sessions/` under `$CODEX_HOME`, defaulting
to `~/.codex`. This does not include the separate ChatGPT chat app's history.
OpenCode sessions are read from `opencode.db` in `$XDG_DATA_HOME/opencode`
(default `~/.local/share/opencode`), using its SQLite message/part storage.
The source database is opened read-only, including uncheckpointed WAL data.
Legacy OpenCode JSON storage is not imported. Use `--agent opencode` with CLI
or MCP searches to filter the indexed sessions.

Rebuild from scratch:

```sh
membot index cursor --reindex
membot index claude
membot index codex
```

Return JSON for scripts:

```sh
membot query "cursor transcripts"
```

Use aliases when you are moving fast:

```sh
membot q "release notes" --text
membot query f README.md --project membot --text
```

## MCP

Run `membot` as an MCP server so ant MCP clients can search indexed
history without shelling out to the CLI.

```json
{
  "mcpServers": {
    "membot": {
      "command": "membot",
      "args": ["mcp"]
    }
  }
}
```

To serve MCP over Streamable HTTP instead of stdio, pass `--server` with an
optional port (default `4222`). It listens on `http://127.0.0.1:<port>/mcp` and
fails if the port is already in use:

```sh
membot mcp --server        # http://127.0.0.1:4222/mcp
membot mcp --server 8080   # http://127.0.0.1:8080/mcp
```

Then index transcripts first:

```sh
membot index all
```

Available MCP tools:

- `search`: full-text search over indexed assistant messages.
- `search_file_context`: find conversations linked to a filename or path.
- `list_projects`: list indexed projects for project filters.

The MCP server speaks over stdin/stdout and is read-only. Use `--db` to point it
at a non-default database.

## Notes

- Query terms use prefix full-text search. Adjacent terms are combined with
  `AND`; use uppercase `OR` and parentheses for grouping.
- File context search matches indexed code citations, inline paths, at-path
  references, and tool file operations.
- Cursor indexing also records repos referenced by `.code-workspace` files.
- `membot service install` runs `membot index all --watch` using a macOS
  LaunchAgent or a per-user systemd service on Debian/Ubuntu-family Linux.

## Development

```sh
make build
make codegen
make lint
```

`make codegen` regenerates the sqlc database package in `internal/db`.
