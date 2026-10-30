// Package opencode imports OpenCode's session/message/part SQLite layout.
package opencode

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/swift1337/membot/internal/db"
	"github.com/swift1337/membot/internal/store"
)

const parserVersion = "opencode-sqlite-v1"

type Options struct {
	Root string
}

type Result struct {
	ProjectsDiscovered int `json:"projects_discovered"`
	ProjectsIndexed    int `json:"projects_indexed"`
	FilesDiscovered    int `json:"files_discovered"`
	FilesIndexed       int `json:"files_indexed"`
	FilesSkipped       int `json:"files_skipped"`
	MessagesIndexed    int `json:"messages_indexed"`
	ParseErrors        int `json:"parse_errors"`
}

type session struct {
	ID, Directory, Title string
	Parent               sql.NullString
	Created, Updated     int64
	Messages             []message
}

type message struct {
	ID, Data         string
	Created, Updated int64
	Parts            []part
}

type part struct {
	ID, Data         string
	Created, Updated int64
}

func DefaultRoot() string {
	if data := os.Getenv("XDG_DATA_HOME"); filepath.IsAbs(data) {
		return filepath.Join(data, "opencode")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "opencode")
}

func Index(ctx context.Context, st *store.Store, opts Options) (Result, error) {
	root := opts.Root
	if root == "" {
		root = DefaultRoot()
	}
	if root == "~" || strings.HasPrefix(root, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return Result{}, fmt.Errorf("resolve OpenCode home: %w", err)
		}
		root = filepath.Join(home, strings.TrimPrefix(root, "~"))
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return Result{}, fmt.Errorf("resolve OpenCode root: %w", err)
	}
	path := filepath.Join(root, "opencode.db")
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return Result{}, nil
	} else if err != nil {
		return Result{}, fmt.Errorf("stat OpenCode database: %w", err)
	}
	sessions, err := readSnapshot(ctx, path)
	if err != nil {
		return Result{}, fmt.Errorf("read OpenCode database %s: %w", path, err)
	}
	source, err := st.Queries().UpsertSource(ctx, db.UpsertSourceParams{
		Kind: "opencode", RootPath: root, DisplayName: text("OpenCode"),
	})
	if err != nil {
		return Result{}, fmt.Errorf("upsert OpenCode source: %w", err)
	}
	result := Result{FilesDiscovered: len(sessions)}
	projects := make(map[string]bool)
	indexedProjects := make(map[string]bool)
	for _, s := range sessions {
		projects[s.Directory] = true
		indexed, err := indexSession(ctx, st, source.ID, path, s)
		if err != nil {
			return result, fmt.Errorf("index OpenCode session %s: %w", s.ID, err)
		}
		if indexed {
			result.FilesIndexed++
			result.MessagesIndexed += len(s.Messages)
			indexedProjects[s.Directory] = true
		} else {
			result.FilesSkipped++
		}
	}
	result.ProjectsDiscovered = len(projects)
	result.ProjectsIndexed = len(indexedProjects)
	return result, nil
}

// A single read transaction sees committed WAL contents and pins one snapshot
// across all three tables. Do not use immutable=1, which would ignore the WAL.
func readSnapshot(ctx context.Context, path string) ([]session, error) {
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}
	conn, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `SELECT id, directory, title, parent_id, time_created, time_updated FROM session ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("query session layout: %w", err)
	}
	var sessions []session
	for rows.Next() {
		var s session
		if err := rows.Scan(&s.ID, &s.Directory, &s.Title, &s.Parent, &s.Created, &s.Updated); err != nil {
			_ = rows.Close()
			return nil, err
		}
		sessions = append(sessions, s)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	for i := range sessions {
		if err := readMessages(ctx, tx, &sessions[i]); err != nil {
			return nil, fmt.Errorf("read session %s: %w", sessions[i].ID, err)
		}
	}
	return sessions, nil
}

func readMessages(ctx context.Context, tx *sql.Tx, s *session) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, data, time_created, time_updated FROM message WHERE session_id = ? ORDER BY time_created, id`, s.ID)
	if err != nil {
		return fmt.Errorf("query message layout: %w", err)
	}
	for rows.Next() {
		var m message
		if err := rows.Scan(&m.ID, &m.Data, &m.Created, &m.Updated); err != nil {
			_ = rows.Close()
			return err
		}
		s.Messages = append(s.Messages, m)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	for i := range s.Messages {
		m := &s.Messages[i]
		rows, err := tx.QueryContext(ctx, `SELECT id, data, time_created, time_updated FROM part WHERE message_id = ? ORDER BY id`, m.ID)
		if err != nil {
			return fmt.Errorf("query part layout: %w", err)
		}
		for rows.Next() {
			var p part
			if err := rows.Scan(&p.ID, &p.Data, &p.Created, &p.Updated); err != nil {
				_ = rows.Close()
				return err
			}
			m.Parts = append(m.Parts, p)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func indexSession(ctx context.Context, st *store.Store, sourceID int64, path string, s session) (bool, error) {
	raw, err := json.Marshal(s)
	if err != nil {
		return false, err
	}
	fingerprint := hash(raw)
	logicalPath := path + "#session=" + url.QueryEscape(s.ID)
	existing, err := st.Queries().GetSourceFileByPath(ctx, db.GetSourceFileByPathParams{SourceID: sourceID, Path: logicalPath})
	if err == nil && existing.Sha256.String == fingerprint && existing.ParserVersion == parserVersion {
		return false, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("read session fingerprint: %w", err)
	}
	tx, err := st.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	q := db.New(tx)
	cwd := s.Directory
	if cwd == "" {
		cwd = filepath.Dir(path)
	}
	slug := strings.ReplaceAll(strings.TrimPrefix(filepath.Clean(cwd), "/"), string(filepath.Separator), "-")
	if slug == "" || slug == "." {
		slug = "unknown"
	}
	now := text(time.Now().UTC().Format(time.RFC3339))
	project, err := q.UpsertProject(ctx, db.UpsertProjectParams{
		CanonicalPath: text(cwd), Slug: slug, Name: text(filepath.Base(cwd)), FirstSeenAt: now, LastSeenAt: now,
	})
	if err != nil {
		return false, fmt.Errorf("upsert project: %w", err)
	}
	sf, err := q.UpsertSourceFile(ctx, db.UpsertSourceFileParams{
		SourceID: sourceID, ProjectID: id(project.ID), Path: logicalPath, Kind: "session",
		Sha256: text(fingerprint), IndexedAt: now, ParserVersion: parserVersion,
	})
	if err != nil {
		return false, fmt.Errorf("upsert session source file: %w", err)
	}
	subagent := int64(0)
	if s.Parent.Valid && s.Parent.String != "" {
		subagent = 1
	}
	c, err := q.UpsertConversation(ctx, db.UpsertConversationParams{
		SourceID: sourceID, ProjectID: id(project.ID), SourceFileID: id(sf.ID), ExternalID: s.ID,
		ParentExternalID: s.Parent, Title: text(s.Title), StartedAt: timestamp(s.Created), EndedAt: timestamp(s.Updated),
		MessageCount: int64(len(s.Messages)), IsSubagent: subagent, RawPath: logicalPath,
	})
	if err != nil {
		return false, fmt.Errorf("upsert conversation: %w", err)
	}
	if err := clearMessages(ctx, q, c.ID); err != nil {
		return false, fmt.Errorf("clear previous session contents: %w", err)
	}
	for i, m := range s.Messages {
		if err := writeMessage(ctx, q, project.ID, c.ID, sf.ID, int64(i+1), cwd, m); err != nil {
			return false, fmt.Errorf("write message %s: %w", m.ID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit session: %w", err)
	}
	return true, nil
}

// Foreign keys deliberately have no cascades in membot's schema.
func clearMessages(ctx context.Context, q *db.Queries, conversationID int64) error {
	messages, err := q.ListConversationMessages(ctx, conversationID)
	if err != nil {
		return err
	}
	for _, m := range messages {
		if err := q.DeleteFileMentionsForMessage(ctx, id(m.ID)); err != nil {
			return err
		}
		if err := q.DeleteToolCallsForMessage(ctx, m.ID); err != nil {
			return err
		}
		blocks, err := q.ListMessageBlocks(ctx, m.ID)
		if err != nil {
			return err
		}
		for _, b := range blocks {
			if err := q.DeleteMessageBlock(ctx, b.ID); err != nil {
				return err
			}
		}
		if err := q.DeleteMessage(ctx, m.ID); err != nil {
			return err
		}
	}
	return nil
}

func text(s string) sql.NullString { return sql.NullString{String: s, Valid: s != ""} }
func id(n int64) sql.NullInt64     { return sql.NullInt64{Int64: n, Valid: true} }
func timestamp(ms int64) sql.NullString {
	if ms <= 0 {
		return sql.NullString{}
	}
	return text(time.UnixMilli(ms).UTC().Format(time.RFC3339Nano))
}
func hash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
