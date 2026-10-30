package cursor

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/swift1337/membot/internal/db"
	"github.com/swift1337/membot/internal/store"
)

const (
	sourceKind    = "cursor"
	parserVersion = "cursor-jsonl-v7"
)

var (
	timestampTagPattern = regexp.MustCompile(`(?s)<timestamp>\s*([^<]+?)\s*</timestamp>`)
	userQueryTagPattern = regexp.MustCompile(`(?s)<user_query>\s*(.*?)\s*</user_query>`)
	codeRefPattern      = regexp.MustCompile("(?m)^```(\\d+):(\\d+):([^\\n`]+)")
	inlineCodePattern   = regexp.MustCompile("`([^`\\n]+)`")
	atPathPattern       = regexp.MustCompile(`@([A-Za-z0-9_./~:-]+)`)
	lineRangePattern    = regexp.MustCompile(`^\d+:\d+:`)
)

type Options struct {
	Root string
	// DesktopRoot is Cursor's User directory. With the default projects root,
	// the installed Desktop location is included automatically.
	DesktopRoot string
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

type projectDir struct {
	Path          string
	Slug          string
	CanonicalPath sql.NullString
	Name          sql.NullString
}

type workspaceFile struct {
	Folders []workspaceFolder `json:"folders"`
}

type workspaceFolder struct {
	Path string `json:"path"`
	Name string `json:"name"`
}

type transcriptFile struct {
	Project projectDir
	Path    string
	Parent  sql.NullString
}

type transcriptLine struct {
	Type           string          `json:"type"`
	Role           string          `json:"role"`
	Timestamp      string          `json:"timestamp"`
	CreatedAt      string          `json:"created_at"`
	CreatedAtCamel string          `json:"createdAt"`
	Message        transcriptMsg   `json:"message"`
	Raw            json.RawMessage `json:"-"`
}

type transcriptMsg struct {
	Content        json.RawMessage `json:"content"`
	Timestamp      string          `json:"timestamp"`
	CreatedAt      string          `json:"created_at"`
	CreatedAtCamel string          `json:"createdAt"`
}

type contentBlock struct {
	Type string          `json:"type"`
	Text string          `json:"text"`
	Raw  json.RawMessage `json:"-"`
}

func DefaultRoot() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(".cursor", "projects")
	}
	return filepath.Join(home, ".cursor", "projects")
}

func Index(ctx context.Context, st *store.Store, opts Options) (Result, error) {
	root := opts.Root
	if root == "" {
		root = DefaultRoot()
	}
	root, err := expandPath(root)
	if err != nil {
		return Result{}, err
	}

	source, err := st.Queries().UpsertSource(ctx, db.UpsertSourceParams{
		Kind:        sourceKind,
		RootPath:    root,
		DisplayName: sql.NullString{String: "Cursor projects", Valid: true},
	})
	if err != nil {
		return Result{}, fmt.Errorf("upsert Cursor source: %w", err)
	}

	projects, transcripts, result, err := discover(root)
	if err != nil {
		return Result{}, err
	}
	desktopRoot := opts.DesktopRoot
	if desktopRoot == "" && root == DefaultRoot() {
		desktopRoot = DefaultDesktopRoot()
	}
	desktop, desktopProjects, err := discoverDesktop(ctx, desktopRoot)
	if err != nil {
		return result, err
	}
	for i := range projects {
		if project, ok := desktopProjects[projects[i].Slug]; ok {
			projects[i].CanonicalPath = project.CanonicalPath
			projects[i].Name = project.Name
		}
	}
	transcriptProjects := make(map[string]projectDir)
	for i := range transcripts {
		if project, ok := desktopProjects[transcripts[i].Project.Slug]; ok {
			transcripts[i].Project = project
		}
		transcriptProjects[externalID(transcripts[i].Path)] = transcripts[i].Project
	}

	now := time.Now().UTC().Format(time.RFC3339)
	indexedProjects := make(map[string]struct{})
	for _, project := range projects {
		if err := upsertDiscoveredProject(ctx, st, project, now); err != nil {
			return result, err
		}
		indexedProjects[project.Slug] = struct{}{}
	}
	for _, chat := range desktop {
		if _, ok := transcriptProjects[externalID(chat.Transcript.Path)]; ok {
			// Exports and Desktop bubbles can contain different turns. Preserve
			// the existing transcript contract instead of replacing export text.
			continue
		}
		indexed, err := indexDesktopConversation(ctx, st, source.ID, chat, now)
		if err != nil {
			return result, err
		}
		indexedProjects[chat.Transcript.Project.Slug] = struct{}{}
		result.FilesDiscovered++
		if indexed {
			result.FilesIndexed++
			result.MessagesIndexed += len(chat.Lines)
		} else {
			result.FilesSkipped++
		}
	}
	for _, transcript := range transcripts {
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		default:
		}

		indexed, messages, parseErrors, err := indexTranscript(ctx, st, source.ID, transcript, now)
		if err != nil {
			return result, err
		}
		if indexed {
			indexedProjects[transcript.Project.Slug] = struct{}{}
			result.FilesIndexed++
			result.MessagesIndexed += messages
			result.ParseErrors += parseErrors
			continue
		}
		result.FilesSkipped++
	}
	result.ProjectsIndexed = len(indexedProjects)
	result.ProjectsDiscovered = len(indexedProjects)

	return result, nil
}

func discover(root string) ([]projectDir, []transcriptFile, Result, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, Result{}, nil
		}
		return nil, nil, Result{}, fmt.Errorf("read Cursor projects root %s: %w", root, err)
	}

	projectsBySlug := make(map[string]projectDir)
	var projects []projectDir
	addProject := func(project projectDir) {
		if _, ok := projectsBySlug[project.Slug]; ok {
			return
		}
		projectsBySlug[project.Slug] = project
		projects = append(projects, project)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		projectPath := filepath.Join(root, entry.Name())
		if !looksLikeProjectDir(projectPath, entry.Name()) {
			continue
		}
		project := newProjectDir(projectPath, entry.Name())
		addProject(project)

		workspaceProjects, err := discoverWorkspaceProjects(project)
		if err != nil {
			return nil, nil, Result{}, err
		}
		for _, workspaceProject := range workspaceProjects {
			addProject(workspaceProject)
		}
	}
	sort.Slice(projects, func(i, j int) bool {
		return projects[i].Slug < projects[j].Slug
	})

	var transcripts []transcriptFile
	for _, project := range projects {
		if project.Path == "" {
			continue
		}
		err := filepath.WalkDir(filepath.Join(project.Path, "agent-transcripts"), func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				return nil
			}
			if filepath.Ext(entry.Name()) != ".jsonl" {
				return nil
			}
			transcripts = append(transcripts, transcriptFile{Project: project, Path: path})
			return nil
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, nil, Result{}, fmt.Errorf("discover transcripts in %s: %w", project.Path, err)
		}
	}
	sort.Slice(transcripts, func(i, j int) bool {
		return transcripts[i].Path < transcripts[j].Path
	})

	return projects, transcripts, Result{
		ProjectsDiscovered: len(projects),
		FilesDiscovered:    len(transcripts),
	}, nil
}

func looksLikeProjectDir(path, name string) bool {
	if _, err := os.Stat(filepath.Join(path, "agent-transcripts")); err == nil {
		return true
	}
	return strings.HasPrefix(name, "Users-") || strings.HasPrefix(name, "Volumes-")
}

func newProjectDir(path, slug string) projectDir {
	canonical := inferCanonicalPath(slug)
	name := slug
	if canonical.Valid {
		name = filepath.Base(canonical.String)
	}
	return projectDir{
		Path:          path,
		Slug:          slug,
		CanonicalPath: canonical,
		Name:          sql.NullString{String: name, Valid: name != ""},
	}
}

func newProjectDirFromCanonicalPath(path string, name string) projectDir {
	name = strings.TrimSpace(name)
	if name == "" {
		name = filepath.Base(path)
	}
	return projectDir{
		Slug:          pathSlug(path),
		CanonicalPath: sql.NullString{String: path, Valid: path != ""},
		Name:          sql.NullString{String: name, Valid: name != ""},
	}
}

func discoverWorkspaceProjects(project projectDir) ([]projectDir, error) {
	if !project.CanonicalPath.Valid {
		return nil, nil
	}

	info, err := os.Stat(project.CanonicalPath.String)
	if err != nil || !info.IsDir() {
		return nil, nil
	}

	entries, err := os.ReadDir(project.CanonicalPath.String)
	if err != nil {
		return nil, fmt.Errorf("read workspace directory %s: %w", project.CanonicalPath.String, err)
	}

	var projects []projectDir
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".code-workspace") {
			continue
		}
		workspacePath := filepath.Join(project.CanonicalPath.String, entry.Name())
		workspaceProjects, err := projectsFromWorkspaceFile(workspacePath)
		if err != nil {
			return nil, err
		}
		projects = append(projects, workspaceProjects...)
	}
	return projects, nil
}

func projectsFromWorkspaceFile(path string) ([]projectDir, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read workspace file %s: %w", path, err)
	}

	var workspace workspaceFile
	if err := json.Unmarshal(data, &workspace); err != nil {
		if cleanErr := json.Unmarshal(cleanWorkspaceJSON(data), &workspace); cleanErr != nil {
			return nil, fmt.Errorf("parse workspace file %s: %w", path, err)
		}
	}

	baseDir := filepath.Dir(path)
	projects := make([]projectDir, 0, len(workspace.Folders))
	seen := make(map[string]struct{})
	for _, folder := range workspace.Folders {
		folderPath := strings.TrimSpace(folder.Path)
		if folderPath == "" || strings.Contains(folderPath, "://") {
			continue
		}
		if !filepath.IsAbs(folderPath) {
			folderPath = filepath.Join(baseDir, folderPath)
		}
		folderPath, err = filepath.Abs(folderPath)
		if err != nil {
			return nil, fmt.Errorf("resolve workspace folder %s in %s: %w", folder.Path, path, err)
		}
		info, err := os.Stat(folderPath)
		if err != nil || !info.IsDir() {
			continue
		}
		slug := pathSlug(folderPath)
		if _, ok := seen[slug]; ok {
			continue
		}
		seen[slug] = struct{}{}
		projects = append(projects, newProjectDirFromCanonicalPath(folderPath, folder.Name))
	}
	return projects, nil
}

func cleanWorkspaceJSON(data []byte) []byte {
	return removeTrailingCommas(stripJSONComments(data))
}

func stripJSONComments(data []byte) []byte {
	cleaned := make([]byte, 0, len(data))
	inString := false
	escaped := false
	for i := 0; i < len(data); i++ {
		ch := data[i]
		if inString {
			cleaned = append(cleaned, ch)
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inString = false
			}
			continue
		}

		if ch == '"' {
			inString = true
			cleaned = append(cleaned, ch)
			continue
		}
		if ch == '/' && i+1 < len(data) {
			switch data[i+1] {
			case '/':
				i += 2
				for i < len(data) && data[i] != '\n' && data[i] != '\r' {
					i++
				}
				if i < len(data) {
					cleaned = append(cleaned, data[i])
				}
				continue
			case '*':
				i += 2
				for i+1 < len(data) && (data[i] != '*' || data[i+1] != '/') {
					if data[i] == '\n' || data[i] == '\r' {
						cleaned = append(cleaned, data[i])
					}
					i++
				}
				if i+1 < len(data) {
					i++
				}
				continue
			}
		}
		cleaned = append(cleaned, ch)
	}
	return cleaned
}

func removeTrailingCommas(data []byte) []byte {
	cleaned := make([]byte, 0, len(data))
	inString := false
	escaped := false
	for i := 0; i < len(data); i++ {
		ch := data[i]
		if inString {
			cleaned = append(cleaned, ch)
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inString = false
			}
			continue
		}

		if ch == '"' {
			inString = true
			cleaned = append(cleaned, ch)
			continue
		}
		if ch == ',' {
			j := i + 1
			for j < len(data) && (data[j] == ' ' || data[j] == '\t' || data[j] == '\n' || data[j] == '\r') {
				j++
			}
			if j < len(data) && (data[j] == ']' || data[j] == '}') {
				continue
			}
		}
		cleaned = append(cleaned, ch)
	}
	return cleaned
}

func pathSlug(path string) string {
	trimmed := strings.TrimPrefix(filepath.Clean(path), string(filepath.Separator))
	return strings.ReplaceAll(trimmed, string(filepath.Separator), "-")
}

func inferCanonicalPath(slug string) sql.NullString {
	prefixes := []string{"Users-", "Volumes-"}
	for _, prefix := range prefixes {
		if strings.HasPrefix(slug, prefix) {
			return sql.NullString{
				String: string(filepath.Separator) + strings.ReplaceAll(slug, "-", string(filepath.Separator)),
				Valid:  true,
			}
		}
	}
	return sql.NullString{}
}

func upsertDiscoveredProject(ctx context.Context, st *store.Store, project projectDir, indexedAt string) error {
	_, err := st.Queries().UpsertProject(ctx, db.UpsertProjectParams{
		CanonicalPath: project.CanonicalPath,
		Slug:          project.Slug,
		Name:          project.Name,
		FirstSeenAt:   sql.NullString{String: indexedAt, Valid: true},
		LastSeenAt:    sql.NullString{String: indexedAt, Valid: true},
	})
	if err != nil {
		return fmt.Errorf("upsert discovered project %s: %w", project.Slug, err)
	}
	return nil
}

func indexTranscript(
	ctx context.Context,
	st *store.Store,
	sourceID int64,
	transcript transcriptFile,
	indexedAt string,
) (bool, int, int, error) {
	info, err := os.Stat(transcript.Path)
	if err != nil {
		return false, 0, 0, fmt.Errorf("stat transcript %s: %w", transcript.Path, err)
	}

	existing, err := st.Queries().GetSourceFileByPath(ctx, db.GetSourceFileByPathParams{
		SourceID: sourceID,
		Path:     transcript.Path,
	})
	if err == nil && sourceFileMetadataUnchanged(existing, info) {
		return false, 0, 0, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, 0, 0, fmt.Errorf("read indexed source file %s: %w", transcript.Path, err)
	}

	hash, err := fileSHA256(transcript.Path)
	if err != nil {
		return false, 0, 0, err
	}
	if sourceFileUnchanged(existing, info, hash) {
		return false, 0, 0, nil
	}
	lines, parseErrors, err := parseTranscriptFile(transcript.Path)
	if err != nil {
		return false, 0, 0, err
	}
	return indexParsedTranscript(ctx, st, sourceID, transcript, indexedAt, info.Size(), info.ModTime(), hash, lines, parseErrors)
}

func indexParsedTranscript(
	ctx context.Context, st *store.Store, sourceID int64, transcript transcriptFile,
	indexedAt string, size int64, modTime time.Time, hash string,
	lines []parsedLine, parseErrors []parseError,
) (bool, int, int, error) {
	tx, err := st.DB().BeginTx(ctx, nil)
	if err != nil {
		return false, 0, 0, fmt.Errorf("begin Cursor transcript transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()
	q := db.New(tx)

	project, err := q.UpsertProject(ctx, db.UpsertProjectParams{
		CanonicalPath: transcript.Project.CanonicalPath,
		Slug:          transcript.Project.Slug,
		Name:          transcript.Project.Name,
		FirstSeenAt:   sql.NullString{String: indexedAt, Valid: true},
		LastSeenAt:    sql.NullString{String: indexedAt, Valid: true},
	})
	if err != nil {
		return false, 0, 0, fmt.Errorf("upsert project %s: %w", transcript.Project.Slug, err)
	}

	sourceFile, err := q.UpsertSourceFile(ctx, db.UpsertSourceFileParams{
		SourceID:      sourceID,
		ProjectID:     sql.NullInt64{Int64: project.ID, Valid: true},
		Path:          transcript.Path,
		Kind:          "transcript",
		SizeBytes:     sql.NullInt64{Int64: size, Valid: true},
		MtimeUnix:     sql.NullInt64{Int64: modTime.Unix(), Valid: true},
		Sha256:        sql.NullString{String: hash, Valid: true},
		IndexedAt:     sql.NullString{String: indexedAt, Valid: true},
		ParserVersion: parserVersion,
	})
	if err != nil {
		return false, 0, 0, fmt.Errorf("upsert source file %s: %w", transcript.Path, err)
	}

	conversationID := externalID(transcript.Path)
	parent := transcript.Parent
	if !parent.Valid {
		parent = parentExternalID(transcript.Path)
	}
	fallbackCreatedAt := modTime.UTC().Format(time.RFC3339)
	startedAt, endedAt := conversationTimes(lines, fallbackCreatedAt)

	// If this chat changes storage representation, invalidate the old snapshot
	// so returning to an unchanged export cannot leave Desktop messages in place.
	if _, err := tx.ExecContext(ctx, `UPDATE source_files SET parser_version = ''
WHERE id IN (SELECT source_file_id FROM conversations WHERE source_id = ? AND external_id = ?)
AND id <> ?`, sourceID, conversationID, sourceFile.ID); err != nil {
		return false, 0, 0, fmt.Errorf("invalidate previous Cursor snapshot: %w", err)
	}
	conversation, err := q.UpsertConversation(ctx, db.UpsertConversationParams{
		SourceID:         sourceID,
		ProjectID:        sql.NullInt64{Int64: project.ID, Valid: true},
		SourceFileID:     sql.NullInt64{Int64: sourceFile.ID, Valid: true},
		ExternalID:       conversationID,
		ParentExternalID: parent,
		Title:            titleFromLines(lines),
		StartedAt:        sql.NullString{String: startedAt, Valid: startedAt != ""},
		EndedAt:          sql.NullString{String: endedAt, Valid: endedAt != ""},
		MessageCount:     int64(len(lines)),
		IsSubagent:       boolInt64(transcript.Parent.Valid || strings.Contains(transcript.Path, string(filepath.Separator)+"subagents"+string(filepath.Separator))),
		RawPath:          transcript.Path,
	})
	if err != nil {
		return false, 0, 0, fmt.Errorf("upsert conversation %s: %w", conversationID, err)
	}
	// A refreshed snapshot can remove turns or blocks (e.g. after a branch edit).
	// Replace dependent rows atomically rather than retaining stale search hits.
	for _, statement := range []string{
		`DELETE FROM file_mentions WHERE message_id IN (SELECT id FROM messages WHERE conversation_id = ?)`,
		`DELETE FROM tool_calls WHERE message_id IN (SELECT id FROM messages WHERE conversation_id = ?)`,
		`DELETE FROM message_blocks WHERE message_id IN (SELECT id FROM messages WHERE conversation_id = ?)`,
		`DELETE FROM messages WHERE conversation_id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, statement, conversation.ID); err != nil {
			return false, 0, 0, fmt.Errorf("replace conversation messages: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM parse_errors WHERE source_file_id = ?`, sourceFile.ID); err != nil {
		return false, 0, 0, fmt.Errorf("replace parse errors: %w", err)
	}

	for _, parseErr := range parseErrors {
		if _, err := q.CreateParseError(ctx, db.CreateParseErrorParams{
			SourceFileID:  sql.NullInt64{Int64: sourceFile.ID, Valid: true},
			RawLine:       sql.NullInt64{Int64: parseErr.Line, Valid: true},
			ParserVersion: parserVersion,
			Error:         parseErr.Error,
			RawHash:       sql.NullString{String: hashString(parseErr.Raw), Valid: true},
		}); err != nil {
			return false, 0, 0, fmt.Errorf("record parse error in %s:%d: %w", transcript.Path, parseErr.Line, err)
		}
	}

	for seq, line := range lines {
		message, err := q.UpsertMessage(ctx, db.UpsertMessageParams{
			ConversationID: conversation.ID,
			SourceFileID:   sql.NullInt64{Int64: sourceFile.ID, Valid: true},
			Role:           line.Role,
			Seq:            int64(seq + 1),
			CreatedAt:      sql.NullString{String: lineCreatedAt(line, fallbackCreatedAt), Valid: true},
			Text:           sql.NullString{String: line.Text(), Valid: line.Text() != ""},
			RawJson:        string(line.Raw),
			RawLine:        sql.NullInt64{Int64: line.LineNumber, Valid: true},
			ContentHash:    hashString(line.Raw),
		})
		if err != nil {
			return false, 0, 0, fmt.Errorf("upsert message %s:%d: %w", transcript.Path, line.LineNumber, err)
		}

		if err := q.DeleteToolCallFileMentionsForMessage(ctx, message.ID); err != nil {
			return false, 0, 0, fmt.Errorf("delete tool call file mentions %s:%d: %w", transcript.Path, line.LineNumber, err)
		}
		if err := q.DeleteToolCallsForMessage(ctx, message.ID); err != nil {
			return false, 0, 0, fmt.Errorf("delete tool calls %s:%d: %w", transcript.Path, line.LineNumber, err)
		}

		if err := indexFileMentions(ctx, q, project.ID, message.ID, line.Text()); err != nil {
			return false, 0, 0, fmt.Errorf("index file mentions %s:%d: %w", transcript.Path, line.LineNumber, err)
		}

		messageCreatedAt := lineCreatedAt(line, fallbackCreatedAt)
		for blockSeq, block := range line.Blocks {
			rawBlock := string(block.Raw)
			messageBlock, err := q.UpsertMessageBlock(ctx, db.UpsertMessageBlockParams{
				MessageID: message.ID,
				Seq:       int64(blockSeq + 1),
				Type:      blockType(block.Type),
				Text:      sql.NullString{String: block.Text, Valid: block.Text != ""},
				RawJson:   sql.NullString{String: rawBlock, Valid: rawBlock != ""},
			})
			if err != nil {
				return false, 0, 0, fmt.Errorf("upsert message block %s:%d: %w", transcript.Path, line.LineNumber, err)
			}

			if block.Type == "tool_use" && len(block.Raw) > 0 {
				if err := indexToolCall(ctx, q, project.ID, message.ID, messageBlock.ID, block.Raw, messageCreatedAt); err != nil {
					return false, 0, 0, fmt.Errorf("index tool call %s:%d: %w", transcript.Path, line.LineNumber, err)
				}
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return false, 0, 0, fmt.Errorf("commit Cursor transcript %s: %w", transcript.Path, err)
	}

	return true, len(lines), len(parseErrors), nil
}

type parsedLine struct {
	LineNumber int64
	Role       string
	CreatedAt  string
	Raw        []byte
	Blocks     []contentBlock
}

func (l parsedLine) Text() string {
	var parts []string
	for _, block := range l.Blocks {
		if block.Text != "" {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "\n\n")
}

type fileMention struct {
	Path      string
	Kind      string
	LineStart int64
	LineEnd   int64
	Snippet   string
}

func indexFileMentions(
	ctx context.Context,
	q *db.Queries,
	projectID int64,
	messageID int64,
	text string,
) error {
	if err := q.DeleteFileMentionsForMessage(ctx, sql.NullInt64{Int64: messageID, Valid: true}); err != nil {
		return err
	}

	mentions := extractFileMentions(text)
	for _, mention := range mentions {
		file, err := q.UpsertFile(ctx, db.UpsertFileParams{
			ProjectID:      sql.NullInt64{Int64: projectID, Valid: true},
			Path:           mention.Path,
			NormalizedPath: sql.NullString{String: normalizedFilePath(mention.Path), Valid: true},
			Kind:           sql.NullString{String: "mentioned", Valid: true},
			Basename:       fileBasename(mention.Path),
		})
		if err != nil {
			return err
		}

		lineStart := sql.NullInt64{}
		if mention.LineStart > 0 {
			lineStart = sql.NullInt64{Int64: mention.LineStart, Valid: true}
		}
		lineEnd := sql.NullInt64{}
		if mention.LineEnd > 0 {
			lineEnd = sql.NullInt64{Int64: mention.LineEnd, Valid: true}
		}
		if _, err := q.CreateFileMention(ctx, db.CreateFileMentionParams{
			FileID:      file.ID,
			MessageID:   sql.NullInt64{Int64: messageID, Valid: true},
			MentionKind: mention.Kind,
			LineStart:   lineStart,
			LineEnd:     lineEnd,
			Snippet:     sql.NullString{String: mention.Snippet, Valid: mention.Snippet != ""},
		}); err != nil {
			return err
		}
	}

	return nil
}

func extractFileMentions(text string) []fileMention {
	if strings.TrimSpace(text) == "" {
		return nil
	}

	seen := make(map[string]struct{})
	mentions := make([]fileMention, 0)
	add := func(candidate, kind string, lineStart, lineEnd int64) {
		path := cleanMentionPath(candidate)
		if path == "" {
			return
		}
		key := normalizedFilePath(path)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		mentions = append(mentions, fileMention{
			Path:      path,
			Kind:      kind,
			LineStart: lineStart,
			LineEnd:   lineEnd,
			Snippet:   truncateMentionSnippet(text),
		})
	}

	for _, match := range codeRefPattern.FindAllStringSubmatch(text, -1) {
		lineStart := parseInt64(match[1])
		lineEnd := parseInt64(match[2])
		add(match[3], "code_ref", lineStart, lineEnd)
	}
	for _, match := range inlineCodePattern.FindAllStringSubmatch(text, -1) {
		add(match[1], "inline_code", 0, 0)
	}
	for _, match := range atPathPattern.FindAllStringSubmatch(text, -1) {
		add(match[1], "at_ref", 0, 0)
	}

	return mentions
}

func cleanMentionPath(candidate string) string {
	candidate = strings.TrimSpace(candidate)
	candidate = strings.Trim(candidate, "`'\".,;:)]}>")
	candidate = strings.TrimPrefix(candidate, "@")
	candidate = lineRangePattern.ReplaceAllString(candidate, "")
	if candidate == "" ||
		strings.Contains(candidate, "://") ||
		strings.ContainsAny(candidate, " \t\n\r") ||
		!strings.Contains(candidate, "/") {
		return ""
	}
	cleaned := normalizedFilePath(candidate)
	if cleaned == "." || cleaned == string(filepath.Separator) {
		return ""
	}
	return cleaned
}

func normalizedFilePath(path string) string {
	return filepath.ToSlash(filepath.Clean(path))
}

func fileBasename(path string) sql.NullString {
	base := filepath.Base(normalizedFilePath(path))
	if base == "" || base == "." || base == "/" {
		return sql.NullString{}
	}
	return sql.NullString{String: base, Valid: true}
}

func truncateMentionSnippet(text string) string {
	text = strings.TrimSpace(strings.ReplaceAll(text, "\n", " "))
	const maxSnippetLength = 240
	if len(text) <= maxSnippetLength {
		return text
	}
	return text[:maxSnippetLength-3] + "..."
}

func parseInt64(value string) int64 {
	var parsed int64
	for _, r := range value {
		if r < '0' || r > '9' {
			return 0
		}
		parsed = parsed*10 + int64(r-'0')
	}
	return parsed
}

type parseError struct {
	Line  int64
	Raw   []byte
	Error string
}

func parseTranscriptFile(path string) ([]parsedLine, []parseError, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("open transcript %s: %w", path, err)
	}
	defer func() {
		_ = file.Close()
	}()

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)

	var lines []parsedLine
	var parseErrors []parseError
	var lineNumber int64
	for scanner.Scan() {
		lineNumber++
		raw := append([]byte(nil), scanner.Bytes()...)
		if len(strings.TrimSpace(string(raw))) == 0 {
			continue
		}

		parsed, err := parseLine(raw, lineNumber)
		if err != nil {
			parseErrors = append(parseErrors, parseError{
				Line:  lineNumber,
				Raw:   raw,
				Error: err.Error(),
			})
			continue
		}
		if parsed.Role == "" {
			continue // Cursor turn lifecycle event, not a message.
		}
		lines = append(lines, parsed)
	}
	if err := scanner.Err(); err != nil {
		return nil, nil, fmt.Errorf("scan transcript %s: %w", path, err)
	}

	return lines, parseErrors, nil
}

func parseLine(raw []byte, lineNumber int64) (parsedLine, error) {
	var line transcriptLine
	if err := json.Unmarshal(raw, &line); err != nil {
		return parsedLine{}, err
	}
	if line.Type == "turn_ended" && line.Role == "" {
		return parsedLine{}, nil
	}
	line.Raw = append([]byte(nil), raw...)

	blocks, err := parseContent(line.Message.Content)
	if err != nil {
		return parsedLine{}, err
	}

	createdAt := createdAtFromLine(line, blocks)
	blocks = cleanCursorTextBlocks(blocks)

	role := line.Role
	if role == "" {
		role = "unknown"
	}
	return parsedLine{
		LineNumber: lineNumber,
		Role:       role,
		CreatedAt:  createdAt,
		Raw:        line.Raw,
		Blocks:     blocks,
	}, nil
}

func cleanCursorTextBlocks(blocks []contentBlock) []contentBlock {
	for i := range blocks {
		blocks[i].Text = cleanCursorText(blocks[i].Text)
	}
	return blocks
}

func cleanCursorText(value string) string {
	value = timestampTagPattern.ReplaceAllString(value, "")
	value = userQueryTagPattern.ReplaceAllString(value, "$1")
	return strings.TrimSpace(value)
}

func createdAtFromLine(line transcriptLine, blocks []contentBlock) string {
	candidates := []string{
		line.Timestamp,
		line.CreatedAt,
		line.CreatedAtCamel,
		line.Message.Timestamp,
		line.Message.CreatedAt,
		line.Message.CreatedAtCamel,
	}
	for _, block := range blocks {
		if match := timestampTagPattern.FindStringSubmatch(block.Text); len(match) == 2 {
			candidates = append(candidates, match[1])
		}
	}
	for _, candidate := range candidates {
		if formatted, ok := parseCursorTimestamp(candidate); ok {
			return formatted
		}
	}
	return ""
}

func parseCursorTimestamp(value string) (string, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", false
	}
	if parsed, err := time.Parse(time.RFC3339, value); err == nil {
		return parsed.UTC().Format(time.RFC3339), true
	}

	base, zoneText, ok := splitCursorTimestamp(value)
	if !ok {
		return "", false
	}
	offsetSeconds, ok := parseUTCOffset(zoneText)
	if !ok {
		return "", false
	}

	location := time.FixedZone(zoneText, offsetSeconds)
	for _, layout := range []string{
		"Monday, Jan 2, 2006, 3:04 PM",
		"Monday, January 2, 2006, 3:04 PM",
		"Jan 2, 2006, 3:04 PM",
		"January 2, 2006, 3:04 PM",
	} {
		parsed, err := time.ParseInLocation(layout, base, location)
		if err == nil {
			return parsed.UTC().Format(time.RFC3339), true
		}
	}
	return "", false
}

func splitCursorTimestamp(value string) (string, string, bool) {
	const marker = " (UTC"
	idx := strings.LastIndex(value, marker)
	if idx == -1 || !strings.HasSuffix(value, ")") {
		return "", "", false
	}
	base := strings.TrimSpace(value[:idx])
	zoneText := strings.TrimSuffix(strings.TrimPrefix(value[idx+2:], "UTC"), ")")
	if base == "" || zoneText == "" {
		return "", "", false
	}
	return base, zoneText, true
}

func parseUTCOffset(value string) (int, bool) {
	if len(value) < 2 {
		return 0, false
	}
	sign := 1
	switch value[0] {
	case '+':
	case '-':
		sign = -1
	default:
		return 0, false
	}

	parts := strings.Split(strings.TrimPrefix(strings.TrimPrefix(value, "+"), "-"), ":")
	hours, err := time.ParseDuration(parts[0] + "h")
	if err != nil {
		return 0, false
	}
	offset := int(hours.Seconds())
	if len(parts) == 2 {
		minutes, err := time.ParseDuration(parts[1] + "m")
		if err != nil {
			return 0, false
		}
		offset += int(minutes.Seconds())
	}
	if len(parts) > 2 {
		return 0, false
	}
	return sign * offset, true
}

func conversationTimes(lines []parsedLine, fallback string) (string, string) {
	startedAt := ""
	endedAt := ""
	for _, line := range lines {
		createdAt := lineCreatedAt(line, fallback)
		if createdAt == "" {
			continue
		}
		if startedAt == "" {
			startedAt = createdAt
		}
		endedAt = createdAt
	}
	if startedAt == "" {
		startedAt = fallback
	}
	if endedAt == "" {
		endedAt = startedAt
	}
	return startedAt, endedAt
}

func lineCreatedAt(line parsedLine, fallback string) string {
	if line.CreatedAt != "" {
		return line.CreatedAt
	}
	return fallback
}

func parseContent(raw json.RawMessage) ([]contentBlock, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}

	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return []contentBlock{{Type: "text", Text: text, Raw: raw}}, nil
	}

	var rawBlocks []json.RawMessage
	if err := json.Unmarshal(raw, &rawBlocks); err != nil {
		return nil, err
	}

	blocks := make([]contentBlock, 0, len(rawBlocks))
	for _, rawBlock := range rawBlocks {
		var block contentBlock
		if err := json.Unmarshal(rawBlock, &block); err != nil {
			return nil, err
		}
		block.Raw = append([]byte(nil), rawBlock...)
		blocks = append(blocks, block)
	}
	return blocks, nil
}

func sourceFileMetadataUnchanged(file db.SourceFile, info os.FileInfo) bool {
	return file.SizeBytes.Valid &&
		file.SizeBytes.Int64 == info.Size() &&
		file.MtimeUnix.Valid &&
		file.MtimeUnix.Int64 == info.ModTime().Unix() &&
		file.ParserVersion == parserVersion
}

func sourceFileUnchanged(file db.SourceFile, info os.FileInfo, hash string) bool {
	return file.SizeBytes.Valid &&
		file.SizeBytes.Int64 == info.Size() &&
		file.MtimeUnix.Valid &&
		file.MtimeUnix.Int64 == info.ModTime().Unix() &&
		file.Sha256.Valid &&
		file.Sha256.String == hash &&
		file.ParserVersion == parserVersion
}

func fileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open %s for hashing: %w", path, err)
	}
	defer func() {
		_ = file.Close()
	}()

	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", fmt.Errorf("hash %s: %w", path, err)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func externalID(path string) string {
	base := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	if base != "" {
		return base
	}
	return path
}

func parentExternalID(path string) sql.NullString {
	parts := strings.Split(filepath.Clean(path), string(filepath.Separator))
	for i, part := range parts {
		if part == "agent-transcripts" && i+1 < len(parts) {
			parent := parts[i+1]
			if parent != externalID(path) {
				return sql.NullString{String: parent, Valid: true}
			}
		}
	}
	return sql.NullString{}
}

func titleFromLines(lines []parsedLine) sql.NullString {
	for _, line := range lines {
		if line.Role != "user" {
			continue
		}
		text := strings.TrimSpace(line.Text())
		if text == "" {
			continue
		}
		text = strings.ReplaceAll(text, "\n", " ")
		if len(text) > 120 {
			text = text[:120]
		}
		return sql.NullString{String: text, Valid: true}
	}
	return sql.NullString{}
}

func blockType(value string) string {
	if value == "" {
		return "unknown"
	}
	return value
}

func boolInt64(value bool) int64 {
	if value {
		return 1
	}
	return 0
}

func hashString(value []byte) string {
	sum := sha256.Sum256(value)
	return hex.EncodeToString(sum[:])
}

func expandPath(path string) (string, error) {
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", fmt.Errorf("resolve home directory: %w", err)
		}
		if path == "~" {
			return home, nil
		}
		path = filepath.Join(home, strings.TrimPrefix(path, "~/"))
	}
	return filepath.Abs(path)
}
