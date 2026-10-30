package cursor

import (
	"database/sql"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIndexDesktop(t *testing.T) {
	t.Parallel()

	// ARRANGE: synthetic Desktop storage, with committed data still in the WAL.
	ctx := t.Context()
	root := t.TempDir()
	desktop := t.TempDir()
	projectPath := filepath.Join(t.TempDir(), "my-project")
	projectSlug := pathSlug(projectPath)
	transcriptPath := filepath.Join(root, projectSlug, "agent-transcripts", "chat.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(transcriptPath), 0o755))
	require.NoError(t, os.WriteFile(transcriptPath, []byte(
		`{"role":"user","message":{"content":"outdated"}}`+"\n"+
			`{"type":"turn_ended","status":"success"}`+"\n"+
			`{"role":"assistant","message":{"content":"obsoleteanswer"}}`), 0o600))
	st, err := openTestStore(ctx, filepath.Join(t.TempDir(), "membot.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })

	// ACT: the JSONL-only path must not turn lifecycle events into messages.
	initial, err := Index(ctx, st, Options{Root: root})
	require.NoError(t, err)
	assert.Equal(t, 2, initial.MessagesIndexed)

	// ARRANGE: the Desktop copy has ordered bubbles and richer tool information.
	dbPath := filepath.Join(desktop, "globalStorage", "state.vscdb")
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	source, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, source.Close()) })
	_, err = source.ExecContext(ctx, `PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0;
CREATE TABLE cursorDiskKV (key TEXT PRIMARY KEY, value BLOB);
CREATE TABLE composerHeaders (composerId TEXT PRIMARY KEY, workspaceId TEXT);
INSERT INTO composerHeaders VALUES ('chat', 'workspace'), ('child', 'workspace');`)
	require.NoError(t, err)
	put := func(key, value string) {
		t.Helper()
		_, err := source.ExecContext(ctx, `INSERT OR REPLACE INTO cursorDiskKV VALUES (?, ?)`, key, value)
		require.NoError(t, err)
	}
	put("composerData:chat", `{"composerId":"chat","createdAt":1770000000000,"fullConversationHeadersOnly":[{"bubbleId":"user"},{"bubbleId":"read"},{"bubbleId":"shell"}]}`)
	put("composerData:child", `{"composerId":"child","createdAt":1770000000000,"subagentInfo":{"parentComposerId":"chat"},"fullConversationHeadersOnly":[{"bubbleId":"user"}]}`)
	put("composerData:empty", `{"composerId":"empty","fullConversationHeadersOnly":[]}`)
	put("bubbleId:chat:user", `{"type":1,"text":"<user_query>Inspect this project</user_query>","createdAt":"2026-05-01T12:34:56.123Z"}`)
	put("bubbleId:child:user", `{"type":1,"text":"Child task"}`)
	put("bubbleId:chat:read", `{"type":2,"text":"Reading","toolFormerData":{"name":"read_file_v2","status":"completed","rawArgs":"{\"path\":\"/tmp/my-project/main.go\"}","result":"originalresult"}}`)
	put("bubbleId:chat:shell", `{"type":2,"toolFormerData":{"name":"run_terminal_command_v2","status":"completed","params":"{\"command\":\"pwd\",\"cwd\":\"/tmp/my-project\"}","result":"shellresult"}}`)
	put("bubbleId:chat:orphan", `{"type":2,"text":"orphanedanswer"}`)
	workspacePath := filepath.Join(desktop, "workspaceStorage", "workspace", "workspace.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(workspacePath), 0o755))
	uri := url.URL{Scheme: "file", Path: projectPath}
	metadata, err := json.Marshal(map[string]string{"folder": uri.String()})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(workspacePath, metadata, 0o600))
	walInfo, err := os.Stat(dbPath + "-wal")
	require.NoError(t, err)
	require.Positive(t, walInfo.Size())
	opts := Options{Root: root, DesktopRoot: desktop}

	// ACT: an existing export wins over a different Desktop snapshot.
	overlap, err := Index(ctx, st, opts)
	require.NoError(t, err)
	assert.Equal(t, 2, overlap.FilesDiscovered)
	assert.Equal(t, 1, overlap.FilesSkipped)
	var original string
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT m.text FROM messages m JOIN conversations c ON c.id=m.conversation_id WHERE c.external_id='chat' AND m.seq=1`).Scan(&original))
	assert.Equal(t, "outdated", original)

	// ACT: losing the export falls back to Desktop without duplicating the chat.
	export, err := os.ReadFile(transcriptPath)
	require.NoError(t, err)
	exportInfo, err := os.Stat(transcriptPath)
	require.NoError(t, err)
	require.NoError(t, os.Remove(transcriptPath))
	indexed, err := Index(ctx, st, opts)
	require.NoError(t, err)
	assert.Equal(t, 2, indexed.FilesDiscovered)
	assert.Equal(t, 1, indexed.FilesIndexed)
	assert.Equal(t, 3, indexed.MessagesIndexed)
	var conversations, messages int
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT count(*) FROM conversations`).Scan(&conversations))
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT count(*) FROM messages`).Scan(&messages))
	assert.Equal(t, 2, conversations)
	assert.Equal(t, 4, messages)
	var text, createdAt, canonical string
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT m.text, m.created_at, p.canonical_path FROM messages m JOIN conversations c ON c.id=m.conversation_id JOIN projects p ON p.id=c.project_id WHERE c.external_id='chat' AND m.seq=1`).Scan(&text, &createdAt, &canonical))
	assert.Equal(t, "Inspect this project", text)
	assert.Equal(t, "2026-05-01T12:34:56Z", createdAt)
	assert.Equal(t, projectPath, canonical)
	var parent string
	var subagent int
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT parent_external_id, is_subagent FROM conversations WHERE external_id='child'`).Scan(&parent, &subagent))
	assert.Equal(t, "chat", parent)
	assert.Equal(t, 1, subagent)
	var cwd, status, arguments string
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT working_directory, status, arguments_json FROM tool_calls WHERE tool_name='run_terminal_command_v2'`).Scan(&cwd, &status, &arguments))
	assert.Equal(t, "/tmp/my-project", cwd)
	assert.Equal(t, "completed", status)
	assert.JSONEq(t, `{"command":"pwd","cwd":"/tmp/my-project"}`, arguments)
	var filePath, kind string
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT f.path, fm.mention_kind FROM files f JOIN file_mentions fm ON fm.file_id=f.id WHERE fm.tool_call_id IS NOT NULL`).Scan(&filePath, &kind))
	assert.Equal(t, "/tmp/my-project/main.go", filePath)
	assert.Equal(t, "tool_read", kind)

	// ACT: unchanged snapshots skip, but a bubble-only change must refresh.
	skipped, err := Index(ctx, st, opts)
	require.NoError(t, err)
	assert.Equal(t, 2, skipped.FilesSkipped)
	assert.Zero(t, skipped.FilesIndexed)
	put("bubbleId:chat:read", `{"type":2,"toolFormerData":{"name":"read_file_v2","status":"error","rawArgs":"{\"path\":\"/tmp/my-project/other.go\"}","result":"replacementresult"}}`)
	updated, err := Index(ctx, st, opts)
	require.NoError(t, err)
	assert.Equal(t, 1, updated.FilesIndexed)
	assert.Equal(t, 1, updated.FilesSkipped)
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT text FROM messages m JOIN conversations c ON c.id=m.conversation_id WHERE c.external_id='chat' AND m.seq=2`).Scan(&text))
	assert.Equal(t, "replacementresult", text)
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT status FROM tool_calls WHERE tool_name='read_file_v2'`).Scan(&status))
	assert.Equal(t, "error", status)

	// ACT: a shortened conversation removes obsolete turns, tools, mentions, FTS.
	put("composerData:chat", `{"composerId":"chat","createdAt":1770000000000,"fullConversationHeadersOnly":[{"bubbleId":"user"}]}`)
	_, err = Index(ctx, st, opts)
	require.NoError(t, err)
	for _, query := range []string{
		`SELECT count(*) FROM tool_calls`,
		`SELECT count(*) FROM file_mentions`,
		`SELECT count(*) FROM message_fts WHERE message_fts MATCH 'originalresult OR replacementresult OR obsoleteanswer OR orphanedanswer OR shellresult'`,
	} {
		var count int
		require.NoError(t, st.DB().QueryRowContext(ctx, query).Scan(&count))
		assert.Zero(t, count, query)
	}
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT count(*) FROM messages`).Scan(&messages))
	assert.Equal(t, 2, messages)

	// ACT: restoring the exact export metadata must invalidate the Desktop copy.
	require.NoError(t, os.WriteFile(transcriptPath, export, 0o600))
	require.NoError(t, os.Chtimes(transcriptPath, exportInfo.ModTime(), exportInfo.ModTime()))
	_, err = Index(ctx, st, opts)
	require.NoError(t, err)
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT m.text FROM messages m JOIN conversations c ON c.id=m.conversation_id WHERE c.external_id='chat' AND m.seq=1`).Scan(&original))
	assert.Equal(t, "outdated", original)
	skipped, err = Index(ctx, st, opts)
	require.NoError(t, err)
	assert.Equal(t, 2, skipped.FilesSkipped)
	assert.Zero(t, skipped.FilesIndexed)
}
