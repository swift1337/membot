package opencode_test

import (
	"database/sql"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/swift1337/membot/internal/indexer/opencode"
	"github.com/swift1337/membot/internal/query"
	"github.com/swift1337/membot/internal/store"
)

func TestIndex(t *testing.T) {
	t.Run("missingDatabase", func(t *testing.T) {
		// ARRANGE
		st := newStore(t)
		root := t.TempDir()

		// ACT
		result, err := opencode.Index(t.Context(), st, opencode.Options{Root: root})

		// ASSERT
		require.NoError(t, err)
		assert.Equal(t, opencode.Result{}, result)
		_, err = os.Stat(filepath.Join(root, "opencode.db"))
		assert.True(t, os.IsNotExist(err))
	})

	t.Run("importsWALAndRefreshesChangedSessions", func(t *testing.T) {
		// ARRANGE #1: keep the source connection open so fixture rows stay in WAL.
		st := newStore(t)
		root, source := newSource(t)
		exec(t, source, `INSERT INTO session VALUES ('s1','/work/project','Example session','parent',1000,9000)`)
		exec(t, source, `INSERT INTO message VALUES ('m1','s1',2000,2000,'{"role":"user","time":{"created":3000}}'), ('m2','s1',4000,4000,'{"role":"assistant","path":{"cwd":"/work/project"}}')`)
		insertPart(t, source, "p1", "m1", map[string]any{"type": "text", "text": "quartz request"})
		insertPart(t, source, "p2", "m2", map[string]any{"type": "reasoning", "text": "amethyst reasoning"})
		insertPart(t, source, "p3", "m2", map[string]any{"type": "file", "filename": "notes.md", "url": "file:///work/project/notes.md"})
		for i, tool := range []string{"read", "write", "edit", "apply_patch"} {
			input := map[string]any{"filePath": tool + ".go"}
			if tool == "apply_patch" {
				input = map[string]any{"patchText": "*** Begin Patch\n*** Update File: patch.go\n*** Move to: renamed.go\n*** End Patch", "workdir": "/work/override"}
			}
			insertPart(t, source, "tool"+string(rune('a'+i)), "m2", map[string]any{
				"type": "tool", "tool": tool, "callID": tool + "-call",
				"state": map[string]any{"status": "completed", "input": input, "output": "sapphire output"},
			})
		}

		// ACT #1
		result, err := opencode.Index(t.Context(), st, opencode.Options{Root: root})

		// ASSERT #1
		require.NoError(t, err)
		assert.Equal(t, opencode.Result{ProjectsDiscovered: 1, ProjectsIndexed: 1, FilesDiscovered: 1, FilesIndexed: 1, MessagesIndexed: 2}, result)
		response, err := query.Search(t.Context(), st, query.Options{Query: "quartz", Agent: "opencode"})
		require.NoError(t, err)
		require.Len(t, response.Result, 1)
		assert.Equal(t, "user", response.Result[0].Role)
		assert.Equal(t, "1970-01-01T00:00:03Z", response.Result[0].CreatedAt)
		assert.Equal(t, "/work/project", response.Result[0].ProjectDir)
		assert.Len(t, response.ToolCalls, 4)
		assert.Len(t, response.RelatedFiles, 6)
		for _, call := range response.ToolCalls {
			assert.Equal(t, "completed", call.Status)
			if call.ToolName == "apply_patch" {
				assert.Equal(t, "/work/override", call.WorkingDirectory)
			} else {
				assert.Equal(t, "/work/project", call.WorkingDirectory)
				arguments, err := json.Marshal(call.Arguments)
				require.NoError(t, err)
				assert.JSONEq(t, `{"filePath":"`+call.ToolName+`.go"}`, string(arguments))
			}
		}
		for _, word := range []string{"amethyst", "sapphire"} {
			hits, err := query.Search(t.Context(), st, query.Options{Query: word, Agent: "opencode"})
			require.NoError(t, err)
			assert.Len(t, hits.Result, 1)
		}
		other, err := query.Search(t.Context(), st, query.Options{Query: "quartz", Agent: "codex"})
		require.NoError(t, err)
		assert.Empty(t, other.Result)
		files, err := query.SearchFileContext(t.Context(), st, query.FileContextOptions{FilenameOrPath: "read.go", Agent: "opencode"})
		require.NoError(t, err)
		require.Len(t, files.Result, 1)
		assert.Equal(t, "/work/project/read.go", files.Result[0].Path)
		assert.Contains(t, files.Result[0].MentionKinds, "tool_read")
		var parent, title, started, ended string
		var subagent int
		require.NoError(t, st.DB().QueryRow(`SELECT parent_external_id, title, started_at, ended_at, is_subagent FROM conversations`).Scan(&parent, &title, &started, &ended, &subagent))
		assert.Equal(t, "parent", parent)
		assert.Equal(t, "Example session", title)
		assert.Equal(t, "1970-01-01T00:00:01Z", started)
		assert.Equal(t, "1970-01-01T00:00:09Z", ended)
		assert.Equal(t, 1, subagent)

		// ACT #2: unchanged rerun does not duplicate any evidence.
		result, err = opencode.Index(t.Context(), st, opencode.Options{Root: root})

		// ASSERT #2
		require.NoError(t, err)
		assert.Equal(t, 1, result.FilesSkipped)
		assert.Zero(t, result.MessagesIndexed)
		assertCounts(t, st, 2, 7, 4, 6)

		// ARRANGE #3: edit and remove parts without touching any timestamps.
		exec(t, source, `UPDATE part SET data='{"type":"text","text":"topaz replacement"}' WHERE id='p1'`)
		exec(t, source, `DELETE FROM part WHERE id != 'p1'`)

		// ACT #3
		result, err = opencode.Index(t.Context(), st, opencode.Options{Root: root})

		// ASSERT #3
		require.NoError(t, err)
		assert.Equal(t, 1, result.FilesIndexed)
		assertCounts(t, st, 2, 1, 0, 0)
		old, err := query.Search(t.Context(), st, query.Options{Query: "quartz", Agent: "opencode"})
		require.NoError(t, err)
		assert.Empty(t, old.Result)
		updated, err := query.Search(t.Context(), st, query.Options{Query: "topaz", Agent: "opencode"})
		require.NoError(t, err)
		assert.Len(t, updated.Result, 1)

		// ARRANGE #4
		exec(t, source, `DELETE FROM part; DELETE FROM message WHERE id='m1'`)

		// ACT #4
		result, err = opencode.Index(t.Context(), st, opencode.Options{Root: root})

		// ASSERT #4
		require.NoError(t, err)
		assert.Equal(t, 1, result.MessagesIndexed)
		assertCounts(t, st, 1, 0, 0, 0)
		removed, err := query.Search(t.Context(), st, query.Options{Query: "topaz", Agent: "opencode"})
		require.NoError(t, err)
		assert.Empty(t, removed.Result)
	})

	t.Run("malformedPartRollsBackSession", func(t *testing.T) {
		// ARRANGE
		st := newStore(t)
		root, source := newSource(t)
		exec(t, source, `INSERT INTO session VALUES ('s1','/work/project','Title',NULL,1000,2000); INSERT INTO message VALUES ('m1','s1',1000,1000,'{"role":"user"}')`)
		insertPart(t, source, "p1", "m1", map[string]any{"type": "text", "text": "original"})
		_, err := opencode.Index(t.Context(), st, opencode.Options{Root: root})
		require.NoError(t, err)
		exec(t, source, `UPDATE part SET data='{'`)

		// ACT
		_, err = opencode.Index(t.Context(), st, opencode.Options{Root: root})

		// ASSERT
		require.ErrorContains(t, err, "decode part p1")
		hits, err := query.Search(t.Context(), st, query.Options{Query: "original"})
		require.NoError(t, err)
		assert.Len(t, hits.Result, 1)
	})
}

func TestDefaultRoot(t *testing.T) {
	// ARRANGE
	root := t.TempDir()
	t.Setenv("XDG_DATA_HOME", root)

	// ACT
	got := opencode.DefaultRoot()

	// ASSERT
	assert.Equal(t, filepath.Join(root, "opencode"), got)
}

func newStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "membot.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	return st
}

func newSource(t *testing.T) (string, *sql.DB) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "source with space?#")
	require.NoError(t, os.MkdirAll(root, 0o700))
	u := url.URL{Scheme: "file", Path: filepath.Join(root, "opencode.db")}
	source, err := sql.Open("sqlite", u.String())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, source.Close()) })
	exec(t, source, `PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0;
CREATE TABLE session (id TEXT PRIMARY KEY, directory TEXT, title TEXT, parent_id TEXT, time_created INTEGER, time_updated INTEGER);
CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT, time_created INTEGER, time_updated INTEGER, data TEXT);
CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT, session_id TEXT, time_created INTEGER, time_updated INTEGER, data TEXT);`)
	return root, source
}

func exec(t *testing.T, conn *sql.DB, statement string, args ...any) {
	t.Helper()
	_, err := conn.ExecContext(t.Context(), statement, args...)
	require.NoError(t, err)
}

func insertPart(t *testing.T, source *sql.DB, id, message string, data map[string]any) {
	t.Helper()
	raw, err := json.Marshal(data)
	require.NoError(t, err)
	exec(t, source, `INSERT INTO part VALUES (?,?,'s1',5000,5000,?)`, id, message, string(raw))
}

func assertCounts(t *testing.T, st *store.Store, messages, blocks, tools, mentions int) {
	t.Helper()
	for _, tt := range []struct {
		table string
		want  int
	}{{"messages", messages}, {"message_blocks", blocks}, {"tool_calls", tools}, {"file_mentions", mentions}} {
		var count int
		require.NoError(t, st.DB().QueryRow("SELECT count(*) FROM "+tt.table).Scan(&count))
		assert.Equal(t, tt.want, count, tt.table)
	}
}
