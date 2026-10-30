package cursor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/swift1337/membot/internal/db"
	"github.com/swift1337/membot/internal/store"
)

type desktopComposer struct {
	ComposerID string `json:"composerId"`
	CreatedAt  int64  `json:"createdAt"`
	Headers    []struct {
		BubbleID string `json:"bubbleId"`
	} `json:"fullConversationHeadersOnly"`
	Workspace struct {
		ID  string `json:"id"`
		URI struct {
			Scheme string `json:"scheme"`
			Path   string `json:"path"`
		} `json:"uri"`
	} `json:"workspaceIdentifier"`
	Subagent struct {
		Parent string `json:"parentComposerId"`
	} `json:"subagentInfo"`
}

type desktopBubble struct {
	Type          int      `json:"type"`
	Text          string   `json:"text"`
	CreatedAt     string   `json:"createdAt"`
	WorkspaceURIs []string `json:"workspaceUris"`
	Tool          struct {
		Name    string `json:"name"`
		Status  string `json:"status"`
		RawArgs string `json:"rawArgs"`
		Params  string `json:"params"`
		Result  string `json:"result"`
	} `json:"toolFormerData"`
}

type desktopConversation struct {
	Transcript transcriptFile
	Lines      []parsedLine
	Hash       string
	Size       int64
	CreatedAt  time.Time
}

// DefaultDesktopRoot returns the installed Cursor Desktop User directory.
func DefaultDesktopRoot() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "Cursor", "User")
	case "windows":
		return filepath.Join(os.Getenv("APPDATA"), "Cursor", "User")
	default:
		config := os.Getenv("XDG_CONFIG_HOME")
		if config == "" {
			config = filepath.Join(home, ".config")
		}
		return filepath.Join(config, "Cursor", "User")
	}
}

func openDesktopDB(path string) (*sql.DB, error) {
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "mode=ro"}
	conn, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, fmt.Errorf("open Cursor Desktop database: %w", err)
	}
	conn.SetMaxOpenConns(1)
	return conn, nil
}

func discoverDesktop(ctx context.Context, root string) ([]desktopConversation, map[string]projectDir, error) {
	projects := make(map[string]projectDir)
	if root == "" {
		return nil, projects, nil
	}
	root, err := expandPath(root)
	if err != nil {
		return nil, nil, err
	}
	path := filepath.Join(root, "globalStorage", "state.vscdb")
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, projects, nil
	} else if err != nil {
		return nil, nil, fmt.Errorf("stat Cursor Desktop database: %w", err)
	}
	conn, err := openDesktopDB(path)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = conn.Close() }()
	// One read transaction includes committed WAL content and gives a consistent
	// composer/bubble snapshot while Cursor is running. Never use immutable=1.
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, fmt.Errorf("read Cursor Desktop snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE name = 'cursorDiskKV'`).Scan(&exists); err != nil {
		return nil, nil, fmt.Errorf("inspect Cursor Desktop schema: %w", err)
	}
	if exists == 0 {
		return nil, projects, nil
	}
	workspaces, composerProjects, err := desktopWorkspaceProjects(ctx, root)
	if err != nil {
		return nil, nil, err
	}
	for _, project := range workspaces {
		projects[project.Slug] = project
	}
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE name = 'composerHeaders'`).Scan(&exists); err != nil {
		return nil, nil, fmt.Errorf("inspect Cursor Desktop header schema: %w", err)
	}
	if exists != 0 {
		headers, err := tx.QueryContext(ctx, `SELECT composerId, workspaceId FROM composerHeaders`)
		if err != nil {
			return nil, nil, fmt.Errorf("read Cursor Desktop workspace headers: %w", err)
		}
		for headers.Next() {
			var id string
			var workspaceID sql.NullString
			if err := headers.Scan(&id, &workspaceID); err != nil {
				_ = headers.Close()
				return nil, nil, fmt.Errorf("scan Cursor Desktop workspace header: %w", err)
			}
			if project, ok := workspaces[workspaceID.String]; ok {
				composerProjects[id] = project
			}
		}
		err = headers.Err()
		_ = headers.Close()
		if err != nil {
			return nil, nil, fmt.Errorf("iterate Cursor Desktop workspace headers: %w", err)
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT value FROM cursorDiskKV WHERE key LIKE 'composerData:%' AND value IS NOT NULL ORDER BY key`)
	if err != nil {
		return nil, nil, fmt.Errorf("list Cursor Desktop composers: %w", err)
	}
	var rawComposers [][]byte
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			_ = rows.Close()
			return nil, nil, fmt.Errorf("read Cursor Desktop composer: %w", err)
		}
		rawComposers = append(rawComposers, raw)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, nil, fmt.Errorf("iterate Cursor Desktop composers: %w", err)
	}
	var chats []desktopConversation
	for _, raw := range rawComposers {
		var composer desktopComposer
		if err := json.Unmarshal(raw, &composer); err != nil {
			return nil, nil, fmt.Errorf("parse Cursor Desktop composer: %w", err)
		}
		if len(composer.Headers) == 0 || composer.ComposerID == "" {
			continue // No ordered legacy messages (for example, a draft).
		}
		chat := desktopConversation{
			Transcript: transcriptFile{
				Path:   filepath.Join(path, "composerData", composer.ComposerID),
				Parent: sql.NullString{String: composer.Subagent.Parent, Valid: composer.Subagent.Parent != ""},
			},
			CreatedAt: time.UnixMilli(composer.CreatedAt),
		}
		project := composerProjects[composer.ComposerID]
		if p, ok := workspaces[composer.Workspace.ID]; ok {
			project = p
		} else if composer.Workspace.URI.Scheme == "file" {
			project = newProjectDirFromCanonicalPath(composer.Workspace.URI.Path, "")
		}
		content := append([]byte(nil), raw...)
		for i, header := range composer.Headers {
			var bubbleRaw []byte
			key := "bubbleId:" + composer.ComposerID + ":" + header.BubbleID
			if err := tx.QueryRowContext(ctx, `SELECT value FROM cursorDiskKV WHERE key = ?`, key).Scan(&bubbleRaw); err != nil {
				return nil, nil, fmt.Errorf("read Cursor Desktop bubble %s: %w", key, err)
			}
			var bubble desktopBubble
			if err := json.Unmarshal(bubbleRaw, &bubble); err != nil {
				return nil, nil, fmt.Errorf("parse Cursor Desktop bubble %s: %w", key, err)
			}
			if project.Slug == "" {
				for _, uri := range bubble.WorkspaceURIs {
					if p := localURIPath(uri); p != "" {
						project = newProjectDirFromCanonicalPath(p, "")
						break
					}
				}
			}
			chat.Lines = append(chat.Lines, parseDesktopBubble(bubble, bubbleRaw, int64(i+1)))
			content = append(content, '\n')
			content = append(content, bubbleRaw...)
		}
		if project.Slug == "" {
			project = newProjectDir("", "cursor-desktop-unassigned")
		}
		chat.Transcript.Project = project
		projects[project.Slug] = project
		chat.Hash = hashString(content)
		chat.Size = int64(len(content))
		chats = append(chats, chat)
	}
	return chats, projects, nil
}

func localURIPath(value string) string {
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "file" || (u.Host != "" && u.Host != "localhost") {
		return ""
	}
	return filepath.FromSlash(u.Path)
}

func desktopWorkspaceProjects(ctx context.Context, root string) (map[string]projectDir, map[string]projectDir, error) {
	workspaces := make(map[string]projectDir)
	composers := make(map[string]projectDir)
	paths, err := filepath.Glob(filepath.Join(root, "workspaceStorage", "*", "workspace.json"))
	if err != nil {
		return nil, nil, fmt.Errorf("discover Cursor Desktop workspaces: %w", err)
	}
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, nil, fmt.Errorf("read Cursor workspace metadata: %w", err)
		}
		var metadata struct {
			Folder string `json:"folder"`
		}
		if err := json.Unmarshal(raw, &metadata); err != nil {
			return nil, nil, fmt.Errorf("parse Cursor workspace metadata: %w", err)
		}
		folder := localURIPath(metadata.Folder)
		if folder == "" {
			continue
		}
		project := newProjectDirFromCanonicalPath(folder, "")
		workspaces[filepath.Base(filepath.Dir(path))] = project
		dbPath := filepath.Join(filepath.Dir(path), "state.vscdb")
		if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
			continue
		}
		conn, err := openDesktopDB(dbPath)
		if err != nil {
			return nil, nil, err
		}
		var data []byte
		err = conn.QueryRowContext(ctx, `SELECT value FROM ItemTable WHERE key = 'composer.composerData'`).Scan(&data)
		_ = conn.Close()
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("read Cursor workspace composers: %w", err)
		}
		var state struct {
			All []struct {
				ID string `json:"composerId"`
			} `json:"allComposers"`
			Selected []string `json:"selectedComposerIds"`
		}
		if err := json.Unmarshal(data, &state); err != nil {
			return nil, nil, fmt.Errorf("parse Cursor workspace composers: %w", err)
		}
		for _, entry := range state.All {
			composers[entry.ID] = project
		}
		for _, id := range state.Selected {
			composers[id] = project
		}
	}
	return workspaces, composers, nil
}

func parseDesktopBubble(bubble desktopBubble, raw []byte, seq int64) parsedLine {
	role := "unknown"
	switch bubble.Type {
	case 1:
		role = "user"
	case 2:
		role = "assistant"
	}
	createdAt, _ := parseCursorTimestamp(bubble.CreatedAt)
	line := parsedLine{LineNumber: seq, Role: role, CreatedAt: createdAt, Raw: raw}
	if bubble.Text != "" {
		line.Blocks = append(line.Blocks, contentBlock{Type: "text", Text: cleanCursorText(bubble.Text)})
	}
	if bubble.Tool.Name != "" {
		args := bubble.Tool.RawArgs
		if !json.Valid([]byte(args)) {
			args = bubble.Tool.Params
		}
		input := json.RawMessage(args)
		if !json.Valid(input) {
			input, _ = json.Marshal(args)
		}
		encoded, _ := json.Marshal(toolUsePayload{Type: "tool_use", Name: bubble.Tool.Name, Input: input, Status: bubble.Tool.Status})
		line.Blocks = append(line.Blocks, contentBlock{Type: "tool_use", Raw: encoded})
		if bubble.Tool.Result != "" {
			line.Blocks = append(line.Blocks, contentBlock{Type: "tool_result", Text: bubble.Tool.Result})
		}
	}
	return line
}

func indexDesktopConversation(ctx context.Context, st *store.Store, sourceID int64, chat desktopConversation, now string) (bool, error) {
	// Mapping changes must refresh an otherwise unchanged chat, too.
	chat.Hash = hashString([]byte(chat.Hash + "\n" + chat.Transcript.Project.Slug))
	existing, err := st.Queries().GetSourceFileByPath(ctx, db.GetSourceFileByPathParams{SourceID: sourceID, Path: chat.Transcript.Path})
	if err == nil && existing.Sha256.String == chat.Hash && existing.ParserVersion == parserVersion {
		return false, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("read indexed Desktop chat: %w", err)
	}
	indexed, _, _, err := indexParsedTranscript(ctx, st, sourceID, chat.Transcript, now, chat.Size, chat.CreatedAt, chat.Hash, chat.Lines, nil)
	return indexed, err
}
