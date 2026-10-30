package opencode

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/swift1337/membot/internal/db"
)

type messageData struct {
	Role string `json:"role"`
	Time struct {
		Created int64 `json:"created"`
	} `json:"time"`
	Path struct {
		Cwd string `json:"cwd"`
	} `json:"path"`
}

type partData struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	Tool     string `json:"tool"`
	CallID   string `json:"callID"`
	Filename string `json:"filename"`
	URL      string `json:"url"`
	State    struct {
		Status string          `json:"status"`
		Input  json.RawMessage `json:"input"`
		Output string          `json:"output"`
		Error  string          `json:"error"`
	} `json:"state"`
}

func writeMessage(ctx context.Context, q *db.Queries, projectID, conversationID, sourceFileID, seq int64, cwd string, m message) error {
	var data messageData
	if err := json.Unmarshal([]byte(m.Data), &data); err != nil {
		return fmt.Errorf("decode message data: %w", err)
	}
	if data.Role == "" {
		return fmt.Errorf("message data has no role")
	}
	if data.Time.Created > 0 {
		m.Created = data.Time.Created
	}
	if data.Path.Cwd != "" {
		cwd = data.Path.Cwd
	}
	parts := make([]partData, len(m.Parts))
	var texts []string
	for i, p := range m.Parts {
		if err := json.Unmarshal([]byte(p.Data), &parts[i]); err != nil {
			return fmt.Errorf("decode part %s: %w", p.ID, err)
		}
		if value := parts[i].searchText(); value != "" {
			texts = append(texts, value)
		}
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	msg, err := q.UpsertMessage(ctx, db.UpsertMessageParams{
		ConversationID: conversationID, SourceFileID: id(sourceFileID), Role: data.Role, Seq: seq,
		CreatedAt: timestamp(m.Created), Text: text(strings.Join(texts, "\n\n")), RawJson: string(raw), ContentHash: hash(raw),
	})
	if err != nil {
		return err
	}
	for i, p := range parts {
		kind := p.Type
		if kind == "" {
			kind = "unknown"
		}
		block, err := q.UpsertMessageBlock(ctx, db.UpsertMessageBlockParams{
			MessageID: msg.ID, Seq: int64(i + 1), Type: kind, Text: text(p.searchText()), RawJson: text(m.Parts[i].Data),
		})
		if err != nil {
			return err
		}
		if p.Type == "file" {
			path := p.Filename
			if u, err := url.Parse(p.URL); err == nil && u.Scheme == "file" {
				path = u.Path
			}
			if err := mention(ctx, q, projectID, msg.ID, 0, cwd, path, "attachment"); err != nil {
				return err
			}
		}
		if p.Type == "tool" && p.Tool != "" {
			if err := writeTool(ctx, q, projectID, msg.ID, block.ID, cwd, m.Created, p); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p partData) searchText() string {
	switch p.Type {
	case "text", "reasoning":
		return p.Text
	case "file":
		return strings.TrimSpace(p.Filename + " " + p.URL)
	case "tool":
		return strings.TrimSpace(strings.Join([]string{p.Tool, string(p.State.Input), p.State.Output, p.State.Error}, "\n"))
	default:
		return ""
	}
}

func writeTool(ctx context.Context, q *db.Queries, projectID, messageID, blockID int64, cwd string, created int64, p partData) error {
	var input struct {
		FilePath         string `json:"filePath"`
		SnakeFilePath    string `json:"file_path"`
		Path             string `json:"path"`
		PatchText        string `json:"patchText"`
		Patch            string `json:"patch"`
		Workdir          string `json:"workdir"`
		Cwd              string `json:"cwd"`
		WorkingDirectory string `json:"working_directory"`
	}
	// Keep arbitrary input shapes intact, including string-valued tool input.
	_ = json.Unmarshal(p.State.Input, &input)
	for _, dir := range []string{input.Workdir, input.WorkingDirectory, input.Cwd} {
		if dir != "" {
			cwd = dir
			break
		}
	}
	call, err := q.CreateToolCall(ctx, db.CreateToolCallParams{
		MessageID: messageID, BlockID: id(blockID), ToolName: p.Tool, ArgumentsJson: text(string(p.State.Input)),
		WorkingDirectory: text(cwd), Status: text(p.State.Status), CreatedAt: timestamp(created),
	})
	if err != nil {
		return fmt.Errorf("create tool %s: %w", p.Tool, err)
	}
	kind := "tool_write"
	var paths []string
	switch strings.ToLower(p.Tool) {
	case "read", "write", "edit":
		if strings.EqualFold(p.Tool, "read") {
			kind = "tool_read"
		}
		for _, path := range []string{input.FilePath, input.SnakeFilePath, input.Path} {
			if path != "" {
				paths = append(paths, path)
				break
			}
		}
	case "apply_patch":
		kind = "tool_patch"
		patch := input.PatchText
		if patch == "" {
			patch = input.Patch
		}
		if patch == "" {
			_ = json.Unmarshal(p.State.Input, &patch)
		}
		for _, match := range patchFiles.FindAllStringSubmatch(patch, -1) {
			paths = append(paths, strings.TrimSpace(match[1]))
		}
	}
	seen := make(map[string]bool)
	for _, path := range paths {
		if seen[path] {
			continue
		}
		seen[path] = true
		if err := mention(ctx, q, projectID, messageID, call.ID, cwd, path, kind); err != nil {
			return err
		}
	}
	return nil
}

var patchFiles = regexp.MustCompile(`(?m)^\*\*\* (?:Update File|Add File|Delete File|Move to): (.+)$`)

func mention(ctx context.Context, q *db.Queries, projectID, messageID, toolID int64, cwd, path, kind string) error {
	if path == "" {
		return nil
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(cwd, path)
	}
	path = filepath.ToSlash(filepath.Clean(path))
	f, err := q.UpsertFile(ctx, db.UpsertFileParams{
		ProjectID: id(projectID), Path: path, NormalizedPath: text(path), Kind: text(kind), Basename: text(filepath.Base(path)),
	})
	if err != nil {
		return err
	}
	tid := id(toolID)
	tid.Valid = toolID != 0
	_, err = q.CreateFileMention(ctx, db.CreateFileMentionParams{
		FileID: f.ID, MessageID: id(messageID), ToolCallID: tid, MentionKind: kind,
	})
	return err
}
