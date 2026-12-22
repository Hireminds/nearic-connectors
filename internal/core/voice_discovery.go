package core

import (
	"bufio"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// AccountSessionHint represents an active session route returned by Nearic Service in bridge.ready
// for an Ed25519-signed personal owner installation.
type AccountSessionHint struct {
	Generation int64  `json:"generation"`
	SessionID  string `json:"sessionId"`
	SourceKey  string `json:"sourceKey"`
	ContextKey string `json:"contextKey"`
}

// LocalConversationCandidate represents a local Codex or Claude Code conversation discovered on disk or env.
type LocalConversationCandidate struct {
	ConversationID string
	ProjectDir     string
	Platform       string
}

var trailingUUIDInFilename = regexp.MustCompile(`([0-9a-fA-F]{8}-(?:[0-9a-fA-F]{4}-){3}[0-9a-fA-F]{12})`)

func mcpOpaqueKey(parts ...string) string {
	raw, err := json.Marshal(parts)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// MatchAccountSessionsToLocal matches opaque MCP session routes from Nearic Service against local
// Codex or Claude Code conversation UUIDs without exposing plaintext IDs to the server.
func MatchAccountSessionsToLocal(
	platform string,
	accountSessions []AccountSessionHint,
	candidates []LocalConversationCandidate,
) []BridgeSessionBinding {
	if len(accountSessions) == 0 || len(candidates) == 0 {
		return nil
	}
	normPlatform := normalizePlatformKey(platform)
	if normPlatform == "auto" {
		normPlatform = ""
	}
	var matched []BridgeSessionBinding
	seenSession := make(map[string]bool, len(accountSessions))

	for _, hint := range accountSessions {
		sid := strings.ToLower(strings.TrimSpace(hint.SessionID))
		if seenSession[sid] || !channelUUID.MatchString(sid) ||
			!opaqueVoiceKeyPattern.MatchString(hint.SourceKey) ||
			!opaqueVoiceKeyPattern.MatchString(hint.ContextKey) {
			continue
		}
		for _, cand := range candidates {
			candPlat := normalizePlatformKey(cand.Platform)
			if normPlatform != "" && candPlat != "" && candPlat != normPlatform {
				continue
			}
			rawID := strings.TrimSpace(cand.ConversationID)
			lowerID := strings.ToLower(rawID)
			if !channelUUID.MatchString(lowerID) {
				continue
			}
			variants := []string{lowerID}
			if rawID != lowerID {
				variants = append(variants, rawID)
			}
			hit := false
			resolvedPlat := candPlat
			for _, idVariant := range variants {
				if (normPlatform == "" || normPlatform == "codex") && (candPlat == "" || candPlat == "codex") &&
					mcpOpaqueKey("mcp-context-v1", hint.SourceKey, idVariant) == hint.ContextKey {
					hit = true
					if resolvedPlat == "" {
						resolvedPlat = "codex"
					}
					break
				}
				if (normPlatform == "" || normPlatform == "claude") && (candPlat == "" || candPlat == "claude") &&
					(mcpOpaqueKey("mcp-context-v1", hint.SourceKey, "claude-code", idVariant) == hint.ContextKey ||
						mcpOpaqueKey("mcp-context-v1", hint.SourceKey, idVariant) == hint.ContextKey) {
					hit = true
					if resolvedPlat == "" {
						resolvedPlat = "claude"
					}
					break
				}
			}
			if hit {
				seenSession[sid] = true
				matched = append(matched, BridgeSessionBinding{
					SessionID:        sid,
					SourceKey:        hint.SourceKey,
					ContextKey:       hint.ContextKey,
					ConversationID:   lowerID,
					ProjectDir:       cand.ProjectDir,
					Platform:         resolvedPlat,
					VoiceWakeCapable: true,
				})
				break
			}
		}
	}
	return matched
}

// DetectLocalConversationPlatform inspects local conversation logs to identify whether a UUID belongs to Codex or Claude Code.
func DetectLocalConversationPlatform(conversationID string) string {
	norm := strings.ToLower(strings.TrimSpace(conversationID))
	if norm == "" {
		return ""
	}
	for _, c := range ScanLocalConversations("") {
		if c.ConversationID == norm && c.Platform != "" {
			return c.Platform
		}
	}
	return ""
}

// ScanLocalConversations discovers local Codex and/or Claude Code conversations on the host filesystem & environment.
// Passing "" or "auto" scans both Codex and Claude Code simultaneously.
func ScanLocalConversations(platform string) []LocalConversationCandidate {
	normPlatform := normalizePlatformKey(platform)
	if normPlatform == "auto" {
		normPlatform = ""
	}
	byKey := make(map[string]LocalConversationCandidate)
	addCandidate := func(plat, id, projectDir string) {
		norm := strings.ToLower(strings.TrimSpace(id))
		if !channelUUID.MatchString(norm) {
			return
		}
		k := plat + ":" + norm
		existing, ok := byKey[k]
		if !ok || (existing.ProjectDir == "" && projectDir != "") {
			byKey[k] = LocalConversationCandidate{
				ConversationID: norm,
				ProjectDir:     projectDir,
				Platform:       plat,
			}
		}
	}

	home, _ := os.UserHomeDir()
	if normPlatform == "" || normPlatform == "codex" {
		if envThread := os.Getenv("CODEX_THREAD_ID"); envThread != "" {
			cwd, _ := os.Getwd()
			addCandidate("codex", envThread, cwd)
		}
		var roots []string
		if codexHome := strings.TrimSpace(os.Getenv("CODEX_HOME")); codexHome != "" {
			roots = append(roots, filepath.Join(codexHome, "sessions"))
		}
		if home != "" {
			roots = append(roots, filepath.Join(home, ".codex", "sessions"))
		}
		for _, root := range roots {
			_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") {
					return nil
				}
				matches := trailingUUIDInFilename.FindAllString(d.Name(), -1)
				if len(matches) > 0 {
					convID := matches[len(matches)-1]
					addCandidate("codex", convID, extractJSONLCwd(path))
				}
				return nil
			})
		}
	}

	if normPlatform == "" || normPlatform == "claude" {
		if envSession := os.Getenv("CLAUDE_CODE_SESSION_ID"); envSession != "" {
			cwd, _ := os.Getwd()
			addCandidate("claude", envSession, cwd)
		}
		var roots []string
		if cfgDir := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); cfgDir != "" {
			roots = append(roots, filepath.Join(cfgDir, "projects"))
		}
		if home != "" {
			roots = append(roots, filepath.Join(home, ".claude", "projects"))
		}
		for _, root := range roots {
			_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") {
					return nil
				}
				base := strings.TrimSuffix(d.Name(), ".jsonl")
				if channelUUID.MatchString(strings.ToLower(base)) {
					addCandidate("claude", base, extractJSONLCwd(path))
				}
				return nil
			})
		}
	}

	out := make([]LocalConversationCandidate, 0, len(byKey))
	for _, c := range byKey {
		out = append(out, c)
	}
	return out
}

// ScanArchivedConversations discovers archived Codex conversations on the host filesystem.
// Passing "", "auto", or "codex" scans $CODEX_HOME/archived_sessions and ~/.codex/archived_sessions
// for .jsonl and .jsonl.zst rollout files while excluding any UUID still present in active sessions.
func ScanArchivedConversations(platform string) []LocalConversationCandidate {
	normPlatform := normalizePlatformKey(platform)
	if normPlatform == "auto" {
		normPlatform = ""
	}
	if normPlatform != "" && normPlatform != "codex" {
		return nil
	}

	active := make(map[string]bool)
	for _, c := range ScanLocalConversations("codex") {
		if c.ConversationID != "" {
			active[c.ConversationID] = true
		}
	}

	var roots []string
	seenRoot := make(map[string]bool)
	addRoot := func(dir string) {
		clean := filepath.Clean(dir)
		if !seenRoot[clean] {
			seenRoot[clean] = true
			roots = append(roots, clean)
		}
	}
	if codexHome := strings.TrimSpace(os.Getenv("CODEX_HOME")); codexHome != "" {
		addRoot(filepath.Join(codexHome, "archived_sessions"))
	}
	if home, _ := os.UserHomeDir(); home != "" {
		addRoot(filepath.Join(home, ".codex", "archived_sessions"))
	}

	byID := make(map[string]LocalConversationCandidate)
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			name := d.Name()
			isJSONL := strings.HasSuffix(name, ".jsonl")
			isZst := strings.HasSuffix(name, ".jsonl.zst")
			if !isJSONL && !isZst {
				return nil
			}
			matches := trailingUUIDInFilename.FindAllString(name, -1)
			if len(matches) == 0 {
				return nil
			}
			convID := strings.ToLower(strings.TrimSpace(matches[len(matches)-1]))
			if !channelUUID.MatchString(convID) || active[convID] {
				return nil
			}
			projectDir := ""
			if isJSONL {
				projectDir = extractJSONLCwd(path)
			}
			existing, ok := byID[convID]
			if !ok || (existing.ProjectDir == "" && projectDir != "") {
				byID[convID] = LocalConversationCandidate{
					ConversationID: convID,
					ProjectDir:     projectDir,
					Platform:       "codex",
				}
			}
			return nil
		})
	}

	out := make([]LocalConversationCandidate, 0, len(byID))
	for _, c := range byID {
		out = append(out, c)
	}
	return out
}

// ArchivedConversationSet returns the set of locally archived Codex conversation UUIDs.
func ArchivedConversationSet(platform string) map[string]bool {
	candidates := ScanArchivedConversations(platform)
	if len(candidates) == 0 {
		return nil
	}
	out := make(map[string]bool, len(candidates))
	for _, c := range candidates {
		if c.ConversationID != "" {
			out[c.ConversationID] = true
		}
	}
	return out
}

func extractJSONLCwd(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 16*1024), 256*1024)
	for lines := 0; lines < 12 && scanner.Scan(); lines++ {
		var entry struct {
			Cwd     string `json:"cwd"`
			Payload struct {
				Cwd string `json:"cwd"`
			} `json:"payload"`
		}
		if json.Unmarshal(scanner.Bytes(), &entry) == nil {
			if dir := strings.TrimSpace(entry.Cwd); dir != "" {
				if st, err := os.Stat(dir); err == nil && st.IsDir() {
					return dir
				}
			}
			if dir := strings.TrimSpace(entry.Payload.Cwd); dir != "" {
				if st, err := os.Stat(dir); err == nil && st.IsDir() {
					return dir
				}
			}
		}
	}
	return ""
}
