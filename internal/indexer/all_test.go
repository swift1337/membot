package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/swift1337/membot/internal/store"
)

func TestFoundSourceNames(t *testing.T) {
	t.Parallel()

	// ARRANGE
	root := t.TempDir()
	cursorRoot := filepath.Join(root, "cursor")
	claudeRoot := filepath.Join(root, "claude")
	codexRoot := filepath.Join(root, "codex")
	openCodeRoot := filepath.Join(root, "opencode")
	for _, dir := range []string{
		cursorRoot,
		filepath.Join(claudeRoot, "projects"),
		filepath.Join(codexRoot, "sessions"),
		openCodeRoot,
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("MkdirAll(%q): %v", dir, err)
		}
	}

	require.NoError(t, os.WriteFile(filepath.Join(openCodeRoot, "opencode.db"), nil, 0o600))

	// ACT
	got := FoundSourceNames(AllOptions{
		Cursor:   CursorOptions{Root: cursorRoot},
		Claude:   ClaudeOptions{Root: claudeRoot},
		Codex:    CodexOptions{Root: codexRoot},
		OpenCode: OpenCodeOptions{Root: openCodeRoot},
	})
	// ASSERT
	want := []string{"Cursor", "Claude", "Codex", "OpenCode"}
	if len(got) != len(want) {
		t.Fatalf("FoundSourceNames() = %#v, want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("source %d = %q, want %q", i, got[i], want[i])
		}
	}

	// ARRANGE: an archive-only Codex store must still participate in index all.
	require.NoError(t, os.Rename(filepath.Join(codexRoot, "sessions"), filepath.Join(codexRoot, "archived_sessions")))
	// ACT / ASSERT
	require.Equal(t, want, FoundSourceNames(AllOptions{
		Cursor:   CursorOptions{Root: cursorRoot},
		Claude:   ClaudeOptions{Root: claudeRoot},
		Codex:    CodexOptions{Root: codexRoot},
		OpenCode: OpenCodeOptions{Root: openCodeRoot},
	}))

	// ARRANGE: Desktop history exists without any exported projects directory.
	desktopRoot := filepath.Join(root, "desktop")
	require.NoError(t, os.MkdirAll(filepath.Join(desktopRoot, "globalStorage"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(desktopRoot, "globalStorage", "state.vscdb"), nil, 0o600))
	require.NoError(t, os.Remove(cursorRoot))
	// ACT / ASSERT
	require.Equal(t, want, FoundSourceNames(AllOptions{
		Cursor:   CursorOptions{Root: cursorRoot, DesktopRoot: desktopRoot},
		Claude:   ClaudeOptions{Root: claudeRoot},
		Codex:    CodexOptions{Root: codexRoot},
		OpenCode: OpenCodeOptions{Root: openCodeRoot},
	}))
}

func TestIndexAllSkipsMissingSources(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "membot.db"))
	if err != nil {
		t.Fatalf("store.Open() error = %v", err)
	}
	t.Cleanup(func() {
		_ = st.Close()
	})

	root := t.TempDir()
	result, err := IndexAll(ctx, st, AllOptions{
		Cursor:   CursorOptions{Root: filepath.Join(root, "missing-cursor")},
		Claude:   ClaudeOptions{Root: filepath.Join(root, "missing-claude")},
		Codex:    CodexOptions{Root: filepath.Join(root, "missing-codex")},
		OpenCode: OpenCodeOptions{Root: filepath.Join(root, "missing-opencode")},
	})
	if err != nil {
		t.Fatalf("IndexAll() error = %v", err)
	}
	if len(result.Indexers) != 0 {
		t.Fatalf("IndexAll() indexers = %#v, want none", result.Indexers)
	}
}
