# OpenCode SQLite importer

`Index(ctx, store, Options{Root: root})` reads `root/opencode.db`. By default the
root is `$XDG_DATA_HOME/opencode` when XDG_DATA_HOME is absolute, otherwise
`~/.local/share/opencode`. A missing database is optional and returns zero counts.

Supported layout: `session(id, directory, title, parent_id, time_created,
time_updated)`, `message(id, session_id, time_created, time_updated, data)`, and
`part(id, message_id, time_created, time_updated, data)`. Message JSON supplies
`role`, `time.created` (milliseconds), and optionally `path.cwd`. Parts support
text, reasoning, file attachments, and tools with `tool`, `callID`, and
`state.{status,input,output,error}`. Other part types are retained as raw blocks
but not added to searchable text. `session_message` and legacy JSON stores are
not supported. Authentication tables are never read.

The source connection uses `mode=ro` and one read transaction, including committed
WAL data. The snapshot is loaded before destination writes. Each session becomes
a logical source file (`opencode.db#session=...`), so file counters count sessions,
not physical database files. Its fingerprint includes imported session metadata,
all message and part IDs, timestamps, and raw JSON. Unchanged sessions are skipped;
changed sessions atomically replace their messages, blocks, tools, and mentions.
Conversation identity is stable, but message/tool IDs may change on refresh.
Malformed JSON aborts the session transaction, preserving previous indexed data;
ParseErrors remains zero because malformed rows are not silently skipped.

Tool input remains JSON in arguments; output/error is searchable text and is also
preserved in the raw block (the destination tool table has no output column).
Read/write/edit paths and apply_patch headers create file mentions, resolving
relative paths against tool workdir, message cwd, or session directory. File
attachments use file URLs when available. Entire sessions deleted from the source
are not pruned, and unreferenced file catalog rows may remain after refresh.
