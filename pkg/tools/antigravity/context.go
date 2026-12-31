package antigravity

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	ConversationSourceCLI = "cli"
	ConversationSourceApp = "app"

	defaultContextMaxTurns = 12
	maxContextTurnsCap     = 40
	defaultContextMaxChars = 12000
	maxContextCharsCap     = 32000
)

// ArtifactInfo describes a markdown artifact stored in a conversation's brain directory.
type ArtifactInfo struct {
	Name      string `json:"name"`
	SizeBytes int64  `json:"size_bytes"`
}

// ContextTurn represents one filtered user or assistant message from transcript.jsonl.
type ContextTurn struct {
	StepIndex int    `json:"step_index"`
	Role      string `json:"role"` // "user" or "assistant"
	Timestamp string `json:"timestamp,omitempty"`
	Text      string `json:"text"`
}

// ContextOptions configures reading a compact conversation context pack.
type ContextOptions struct {
	ConversationID   string
	Source           string // "", "all", "cli", or "app"
	MaxTurns         int
	MaxChars         int
	IncludeArtifacts bool
	ArtifactName     string
}

// ConversationContext holds the token-efficient context extracted from an Antigravity conversation.
type ConversationContext struct {
	ConversationID  string            `json:"conversation_id"`
	Source          string            `json:"source"` // "cli" or "app"
	Title           string            `json:"title,omitempty"`
	Modified        string            `json:"modified,omitempty"`
	TotalTurns      int               `json:"total_turns"`
	ReturnedTurns   int               `json:"returned_turns"`
	FirstRequest    string            `json:"first_request,omitempty"`
	RecentTurns     []ContextTurn     `json:"recent_turns,omitempty"`
	Artifacts       []ArtifactInfo    `json:"artifacts,omitempty"`
	ArtifactContent map[string]string `json:"artifact_content,omitempty"`
	Truncated       bool              `json:"truncated,omitempty"`
	Note            string            `json:"note,omitempty"`
}

type transcriptEntry struct {
	StepIndex int    `json:"step_index"`
	Source    string `json:"source"`
	Type      string `json:"type"`
	CreatedAt string `json:"created_at"`
	Content   string `json:"content"`
}

var (
	annotationTitleRx = regexp.MustCompile(`title:"((?:\\.|[^"\\])*)"`)
	userRequestRx     = regexp.MustCompile(`(?s)<USER_REQUEST>\s*(.*?)\s*</USER_REQUEST>`)
	metaBlockRx       = regexp.MustCompile(`(?s)<(?:ADDITIONAL_METADATA|USER_SETTINGS_CHANGE|SYSTEM_MESSAGE)>.*?</(?:ADDITIONAL_METADATA|USER_SETTINGS_CHANGE|SYSTEM_MESSAGE)>`)
	validConvIDRx     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{3,127}$`)
)

func defaultAntigravityDirs() (cliDir, appDir string) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", ""
	}
	return filepath.Join(home, ".gemini", "antigravity-cli"),
		filepath.Join(home, ".gemini", "antigravity")
}

func parseAnnotationTitle(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	m := annotationTitleRx.FindStringSubmatch(string(data))
	if m == nil {
		return ""
	}
	raw := m[1]
	// Unescape standard protobuf double-quoted escapes while preserving UTF-8.
	raw = strings.ReplaceAll(raw, `\"`, `"`)
	raw = strings.ReplaceAll(raw, `\\`, `\`)
	raw = strings.ReplaceAll(raw, `\n`, " ")
	return strings.TrimSpace(raw)
}

func listArtifacts(brainConvDir string) []ArtifactInfo {
	entries, err := os.ReadDir(brainConvDir)
	if err != nil {
		return nil
	}
	var out []ArtifactInfo
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(strings.ToLower(name), ".md") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, ArtifactInfo{Name: name, SizeBytes: info.Size()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func artifactNames(infos []ArtifactInfo) []string {
	if len(infos) == 0 {
		return nil
	}
	names := make([]string, len(infos))
	for i, a := range infos {
		names[i] = a.Name
	}
	return names
}

func formatBytesShort(n int64) string {
	switch {
	case n >= 1024*1024:
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	case n >= 1024:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func listLocalConversations(source, rootDir string) []ConversationInfo {
	if rootDir == "" {
		return nil
	}
	brainDir := filepath.Join(rootDir, "brain")
	entries, err := os.ReadDir(brainDir)
	if err != nil {
		return nil
	}
	var out []ConversationInfo
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		id := e.Name()
		if !validConvIDRx.MatchString(id) {
			continue
		}
		convDir := filepath.Join(brainDir, id)
		transcriptPath := filepath.Join(convDir, ".system_generated", "logs", "transcript.jsonl")
		tInfo, tErr := os.Stat(transcriptPath)
		arts := listArtifacts(convDir)
		if tErr != nil && len(arts) == 0 {
			continue
		}

		title := ""
		if annPath := filepath.Join(rootDir, "annotations", id+".pbtxt"); annPath != "" {
			title = parseAnnotationTitle(annPath)
		}
		modTime := time.Time{}
		sizeBytes := int64(0)
		if tErr == nil {
			modTime = tInfo.ModTime()
			sizeBytes = tInfo.Size()
		} else if fi, err := e.Info(); err == nil {
			modTime = fi.ModTime()
		}
		if dbInfo, err := os.Stat(filepath.Join(rootDir, "conversations", id+".db")); err == nil {
			sizeBytes += dbInfo.Size()
			if dbInfo.ModTime().After(modTime) {
				modTime = dbInfo.ModTime()
			}
		}
		if title == "" && tErr == nil {
			if first := peekFirstUserPrompt(transcriptPath); first != "" {
				if len(first) > 72 {
					title = first[:72] + "..."
				} else {
					title = first
				}
			}
		}
		if title == "" {
			title = "(untitled)"
		}

		out = append(out, ConversationInfo{
			ID:        id,
			Source:    source,
			Size:      formatBytesShort(sizeBytes),
			Modified:  modTime.Format("2006-01-02 15:04"),
			Status:    "saved",
			Title:     title,
			Artifacts: artifactNames(arts),
		})
	}
	return out
}

func mergeConversations(cliList, appList []ConversationInfo, sourceFilter, query, sortBy string, limit int) []ConversationInfo {
	src := strings.ToLower(strings.TrimSpace(sourceFilter))
	if src == "" {
		src = "all"
	}

	byID := make(map[string]ConversationInfo, len(cliList)+len(appList))
	order := make([]string, 0, len(cliList)+len(appList))

	addOrMerge := func(c ConversationInfo) {
		if existing, ok := byID[c.ID]; ok {
			// Prefer CLI entry for resumability, but enrich missing metadata from App.
			if existing.Title == "" || existing.Title == "(untitled)" {
				existing.Title = c.Title
			}
			if len(existing.Artifacts) == 0 && len(c.Artifacts) > 0 {
				existing.Artifacts = c.Artifacts
			}
			byID[c.ID] = existing
			return
		}
		byID[c.ID] = c
		order = append(order, c.ID)
	}

	if src == "all" || src == ConversationSourceCLI {
		for _, c := range cliList {
			if c.Source == "" {
				c.Source = ConversationSourceCLI
			}
			addOrMerge(c)
		}
	}
	if src == "all" || src == ConversationSourceApp {
		for _, c := range appList {
			if c.Source == "" {
				c.Source = ConversationSourceApp
			}
			addOrMerge(c)
		}
	}

	q := strings.ToLower(strings.TrimSpace(query))
	out := make([]ConversationInfo, 0, len(order))
	for _, id := range order {
		c := byID[id]
		if q != "" {
			match := strings.Contains(strings.ToLower(c.ID), q) ||
				strings.Contains(strings.ToLower(c.Title), q) ||
				strings.Contains(strings.ToLower(c.Status), q) ||
				strings.Contains(strings.ToLower(c.Source), q)
			if !match {
				for _, a := range c.Artifacts {
					if strings.Contains(strings.ToLower(a), q) {
						match = true
						break
					}
				}
			}
			if !match {
				continue
			}
		}
		out = append(out, c)
	}

	switch strings.ToLower(strings.TrimSpace(sortBy)) {
	case "age":
		sort.SliceStable(out, func(i, j int) bool {
			return out[i].Modified < out[j].Modified
		})
	case "size":
		sort.SliceStable(out, func(i, j int) bool {
			return parseSizeBytes(out[i].Size) > parseSizeBytes(out[j].Size)
		})
	default:
		// Default: most recently modified first.
		sort.SliceStable(out, func(i, j int) bool {
			return out[i].Modified > out[j].Modified
		})
	}

	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

func parseSizeBytes(s string) float64 {
	parts := strings.Fields(strings.TrimSpace(s))
	if len(parts) == 0 {
		return 0
	}
	var val float64
	_, _ = fmt.Sscanf(parts[0], "%f", &val)
	if len(parts) < 2 {
		return val
	}
	switch strings.ToUpper(parts[1]) {
	case "KB":
		return val * 1024
	case "MB":
		return val * 1024 * 1024
	case "GB":
		return val * 1024 * 1024 * 1024
	case "TB":
		return val * 1024 * 1024 * 1024 * 1024
	default:
		return val
	}
}

func cleanUserContent(raw string) string {
	if m := userRequestRx.FindStringSubmatch(raw); m != nil {
		return strings.TrimSpace(m[1])
	}
	cleaned := metaBlockRx.ReplaceAllString(raw, "")
	return strings.TrimSpace(cleaned)
}

func peekFirstUserPrompt(transcriptPath string) string {
	f, err := os.Open(transcriptPath)
	if err != nil {
		return ""
	}
	defer f.Close()

	rd := bufio.NewReaderSize(f, 64*1024)
	for i := 0; i < 20; i++ {
		line, err := rd.ReadBytes('\n')
		if len(line) > 0 {
			var entry transcriptEntry
			if json.Unmarshal(line, &entry) == nil && entry.Type == "USER_INPUT" {
				if txt := cleanUserContent(entry.Content); txt != "" {
					txt = strings.ReplaceAll(txt, "\r\n", " ")
					txt = strings.ReplaceAll(txt, "\n", " ")
					return strings.TrimSpace(txt)
				}
			}
		}
		if err != nil {
			break
		}
	}
	return ""
}

func parseTranscriptTurns(r io.Reader) (firstReq string, turns []ContextTurn, total int) {
	rd := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := rd.ReadBytes('\n')
		if len(line) > 0 {
			var entry transcriptEntry
			if json.Unmarshal(line, &entry) == nil {
				switch entry.Type {
				case "USER_INPUT":
					txt := cleanUserContent(entry.Content)
					if txt != "" {
						if firstReq == "" {
							firstReq = txt
						}
						turns = append(turns, ContextTurn{
							StepIndex: entry.StepIndex,
							Role:      "user",
							Timestamp: entry.CreatedAt,
							Text:      txt,
						})
					}
				case "PLANNER_RESPONSE":
					txt := strings.TrimSpace(entry.Content)
					if txt != "" {
						turns = append(turns, ContextTurn{
							StepIndex: entry.StepIndex,
							Role:      "assistant",
							Timestamp: entry.CreatedAt,
							Text:      txt,
						})
					}
				}
			}
		}
		if err != nil {
			break
		}
	}
	return firstReq, turns, len(turns)
}

func resolveConversationLocation(id, source, cliDir, appDir string) (foundSource, rootDir, convDir string, err error) {
	if !validConvIDRx.MatchString(id) {
		return "", "", "", fmt.Errorf("invalid conversation_id %q", id)
	}
	type candidate struct {
		source string
		root   string
	}
	var cands []candidate
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "", "all":
		cands = []candidate{
			{ConversationSourceCLI, cliDir},
			{ConversationSourceApp, appDir},
		}
	case ConversationSourceCLI:
		cands = []candidate{{ConversationSourceCLI, cliDir}}
	case ConversationSourceApp:
		cands = []candidate{{ConversationSourceApp, appDir}}
	default:
		return "", "", "", fmt.Errorf("invalid source %q: must be 'all', 'cli', or 'app'", source)
	}

	for _, c := range cands {
		if c.root == "" {
			continue
		}
		dir := filepath.Join(c.root, "brain", id)
		if info, statErr := os.Stat(dir); statErr == nil && info.IsDir() {
			return c.source, c.root, dir, nil
		}
	}
	return "", "", "", fmt.Errorf("conversation %q not found in local Antigravity stores", id)
}

func isSafeArtifactName(name string) bool {
	if name == "" || name != filepath.Base(name) {
		return false
	}
	if strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return false
	}
	return strings.HasSuffix(strings.ToLower(name), ".md")
}

func truncateRunes(s string, maxChars int) (string, bool) {
	if maxChars <= 0 {
		return "", len(s) > 0
	}
	r := []rune(s)
	if len(r) <= maxChars {
		return s, false
	}
	return string(r[:maxChars]) + "\n...[truncated]", true
}

func readConversationContext(opts ContextOptions, cliDir, appDir string) (ConversationContext, error) {
	id := strings.TrimSpace(opts.ConversationID)
	src, rootDir, convDir, err := resolveConversationLocation(id, opts.Source, cliDir, appDir)
	if err != nil {
		return ConversationContext{}, err
	}

	maxTurns := opts.MaxTurns
	if maxTurns <= 0 {
		maxTurns = defaultContextMaxTurns
	}
	if maxTurns > maxContextTurnsCap {
		maxTurns = maxContextTurnsCap
	}
	maxChars := opts.MaxChars
	if maxChars <= 0 {
		maxChars = defaultContextMaxChars
	}
	if maxChars > maxContextCharsCap {
		maxChars = maxContextCharsCap
	}

	ctxOut := ConversationContext{
		ConversationID: id,
		Source:         src,
		Title:          parseAnnotationTitle(filepath.Join(rootDir, "annotations", id+".pbtxt")),
		Artifacts:      listArtifacts(convDir),
	}
	if src == ConversationSourceApp {
		ctxOut.Note = "Source is Desktop App. To resume directly via agy_run_task(conversation_id), import it once in `agy` (/resume -> Tab -> Other -> Enter -> y), or delegate a fresh task brief using this context."
	}

	// If a specific artifact is requested, read only that artifact cleanly within maxChars.
	if artName := strings.TrimSpace(opts.ArtifactName); artName != "" {
		if !isSafeArtifactName(artName) {
			return ConversationContext{}, fmt.Errorf("invalid artifact_name %q (must be a single .md filename)", artName)
		}
		artPath := filepath.Join(convDir, artName)
		data, readErr := os.ReadFile(artPath)
		if readErr != nil {
			return ConversationContext{}, fmt.Errorf("read artifact %q: %w", artName, readErr)
		}
		text, trunc := truncateRunes(strings.TrimSpace(string(data)), maxChars)
		ctxOut.ArtifactContent = map[string]string{artName: text}
		ctxOut.Truncated = trunc
		return ctxOut, nil
	}

	remaining := maxChars
	transcriptPath := filepath.Join(convDir, ".system_generated", "logs", "transcript.jsonl")
	if info, statErr := os.Stat(transcriptPath); statErr == nil {
		ctxOut.Modified = info.ModTime().Format("2006-01-02 15:04")
		f, openErr := os.Open(transcriptPath)
		if openErr == nil {
			firstReq, allTurns, total := parseTranscriptTurns(f)
			_ = f.Close()
			ctxOut.TotalTurns = total

			if firstReq != "" {
				clipped, trunc := truncateRunes(firstReq, minInt(1200, remaining/4))
				ctxOut.FirstRequest = clipped
				remaining -= len([]rune(clipped))
				if trunc {
					ctxOut.Truncated = true
				}
			}

			start := len(allTurns) - maxTurns
			if start < 0 {
				start = 0
			}
			window := allTurns[start:]
			// Reserve space for artifact excerpts if requested and artifacts exist.
			turnBudget := remaining
			if opts.IncludeArtifacts && len(ctxOut.Artifacts) > 0 && remaining > 1200 {
				turnBudget = (remaining * 2) / 3
			}

			// Keep newest turns first within turnBudget, then reverse back to chronological order.
			var kept []ContextTurn
			used := 0
			for i := len(window) - 1; i >= 0; i-- {
				t := window[i]
				// Cap individual giant assistant replies so multiple turns fit comfortably.
				perTurnCap := 2200
				if len(window) <= 4 {
					perTurnCap = max(2200, turnBudget/len(window))
				}
				txt, trunc := truncateRunes(t.Text, perTurnCap)
				if trunc {
					ctxOut.Truncated = true
				}
				cost := len([]rune(txt))
				if used+cost > turnBudget {
					left := turnBudget - used
					if left > 200 {
						txt, _ = truncateRunes(txt, left)
						t.Text = txt
						kept = append(kept, t)
						used += len([]rune(txt))
					}
					ctxOut.Truncated = true
					break
				}
				t.Text = txt
				kept = append(kept, t)
				used += cost
			}
			// Reverse to chronological order.
			for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
				kept[i], kept[j] = kept[j], kept[i]
			}
			ctxOut.RecentTurns = kept
			ctxOut.ReturnedTurns = len(kept)
			remaining -= used
		}
	}

	if opts.IncludeArtifacts && len(ctxOut.Artifacts) > 0 && remaining > 200 {
		ctxOut.ArtifactContent = make(map[string]string, len(ctxOut.Artifacts))
		perArt := remaining / len(ctxOut.Artifacts)
		if perArt < 200 {
			perArt = 200
		}
		for _, a := range ctxOut.Artifacts {
			if remaining <= 100 {
				ctxOut.Truncated = true
				break
			}
			data, readErr := os.ReadFile(filepath.Join(convDir, a.Name))
			if readErr != nil {
				continue
			}
			limit := minInt(perArt, remaining)
			txt, trunc := truncateRunes(strings.TrimSpace(string(data)), limit)
			if trunc {
				ctxOut.Truncated = true
			}
			ctxOut.ArtifactContent[a.Name] = txt
			remaining -= len([]rune(txt))
		}
	}

	if ctxOut.Title == "" && ctxOut.FirstRequest != "" {
		ctxOut.Title, _ = truncateRunes(strings.ReplaceAll(ctxOut.FirstRequest, "\n", " "), 72)
	}
	return ctxOut, nil
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// Ensure errors package is used for future sentinel exports.
var _ = errors.New
