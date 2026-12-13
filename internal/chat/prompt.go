package chat

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"

	gitchatv1 "github.com/pders01/git-chat/gen/go/gitchat/v1"
	"github.com/pders01/git-chat/internal/chat/llm"
	"github.com/pders01/git-chat/internal/repo"
	"github.com/pders01/git-chat/internal/storage"
)

// Context budget caps. Each has a sensible default for small local
// models (Gemma 4B, 4K practical context) and can be overridden at
// runtime via the config Registry (DB override → env → default). The
// compiled-in defaults live in service.go alongside the other chat
// tunable fallbacks.
//
// Env vars:
//
//	GITCHAT_MAX_FILE_BYTES      — per @-file injection cap (default 4096)
//	GITCHAT_MAX_TOTAL_INJECT    — total @-file budget per turn (default 12288)
//	GITCHAT_MAX_BASELINE_BYTES  — overview doc cap (default 4096)

// recentCommits returns a short git log (last 5 commits) for baseline
// context so recent changes are available even without tools.
func (s *Service) recentCommits(ctx context.Context, r *repo.Entry) string {
	n := s.cfgInt(ctx, "GITCHAT_RECENT_COMMITS", defaultRecentCommitCount)
	commits, _, err := r.ListCommits(ctx, "", n, 0, "")
	if err != nil || len(commits) == 0 {
		return ""
	}
	var sb strings.Builder
	for _, c := range commits {
		fmt.Fprintf(&sb, "- %s %s (%s)\n", c.ShortSha, c.Message, c.AuthorName)
	}
	return strings.TrimRight(sb.String(), "\n")
}

// overviewFiles is the ordered fallback list for "the file that describes
// this repo." First one that exists at HEAD wins. README-like conventions
// first, then architecture docs, then meta-context files.
var overviewFiles = []string{
	"README.md",
	"README",
	"readme.md",
	"docs/ARCHITECTURE.md",
	"ARCHITECTURE.md",
	"docs/architecture.md",
	"CLAUDE.md",
	"AGENTS.md",
	"CONTRIBUTING.md",
}

// filePattern matches `@path/to/file` references. We intentionally keep
// the character class narrow (no spaces, no parentheses, no escaped
// characters) to avoid false positives inside prose like "see @app.ts".
var filePattern = regexp.MustCompile(`@([A-Za-z0-9][\w\-./]*\.[A-Za-z0-9]+|[A-Za-z0-9][\w\-./]*/)`)

// buildPrompt turns the session history + new user turn into a llm.Request
// messages slice. Prompt assembly order (outermost → innermost):
//
//  1. Baseline system instructions (honest, non-hallucination behaviour)
//  2. Repo fingerprint: name, default branch, HEAD SHA
//  3. Top-level file/directory listing
//  4. Overview file (README / ARCHITECTURE.md / etc) — truncated
//  5. @file mentions from the user's message — truncated per file and in aggregate
//  6. Prior chat history
//  7. Current user turn
//
// Steps 3-5 are what the grounding story depends on. Without them, Gemma
// is happy to confabulate from the repo name alone.
func (s *Service) buildPrompt(
	ctx context.Context,
	repoEntry *repo.Entry,
	sessionHistory []*storage.MessageRow,
	userText string,
	currentAttachments []llm.Attachment,
	historyAttachments map[string][]*storage.AttachmentRow,
	historyToolEvents map[string][]*storage.ToolEventRow,
	toolSpecs []llm.ToolSpec,
) []llm.Message {
	// Prompt is split into two system messages so providers that
	// support explicit caching (Anthropic) can pin the stable prefix.
	// Block A: base rules + repo layout + overview doc — stable across
	// turns until HEAD or README change, which is still many turns for
	// most sessions. Block B: HEAD, recent commits, @-mention
	// resolutions — changes every commit or every turn. Providers
	// without explicit cache controls also benefit because most
	// servers hash-match a stable prefix automatically.
	var stable strings.Builder
	stable.WriteString(baseSystemPromptStable(repoEntry.Label, toolSpecs))
	if tree := s.baselineTree(ctx, repoEntry); tree != "" {
		stable.WriteString("\n\n## Repository layout (2 levels)\n\n")
		stable.WriteString(tree)
	}
	if overview, label := s.overviewDoc(ctx, repoEntry); overview != "" {
		fmt.Fprintf(&stable, "\n\n## Project overview (from `%s`)\n\n```\n%s\n```", label, overview)
	}
	// Append per-profile custom system prompt if configured.
	if s.Config != nil {
		if custom := s.Config.GetCtx(ctx, "LLM_SYSTEM_PROMPT"); custom != "" {
			stable.WriteString("\n\n## Additional instructions\n\n")
			stable.WriteString(custom)
		}
	}

	var volatile strings.Builder
	fmt.Fprintf(&volatile, "## Current repo state\n\n- default branch: %s\n- HEAD: %s\n",
		repoEntry.DefaultBranch, repoEntry.HeadCommit())
	if recentLog := s.recentCommits(ctx, repoEntry); recentLog != "" {
		volatile.WriteString("\n## Recent commits\n\n")
		volatile.WriteString(recentLog)
	}
	if inj := s.resolveMentions(ctx, repoEntry, userText); inj != "" {
		volatile.WriteString("\n\n## Files you were shown\n\n")
		volatile.WriteString(inj)
	}

	msgs := make([]llm.Message, 0, len(sessionHistory)+3)
	msgs = append(msgs, llm.Message{Role: llm.RoleSystem, Content: stable.String()})
	msgs = append(msgs, llm.Message{Role: llm.RoleSystem, Content: volatile.String()})
	for _, m := range sessionHistory {
		var atts []llm.Attachment
		if m.Role == "user" {
			if rows, ok := historyAttachments[m.ID]; ok {
				atts = make([]llm.Attachment, 0, len(rows))
				for _, a := range rows {
					atts = append(atts, llm.Attachment{
						MimeType: a.MimeType,
						Filename: a.Filename,
						Data:     a.Data,
					})
				}
			}
		}
		var toolCalls []llm.ToolCall
		if m.Role == "assistant" {
			if evs, ok := historyToolEvents[m.ID]; ok {
				toolCalls = make([]llm.ToolCall, 0, len(evs))
				for _, e := range evs {
					toolCalls = append(toolCalls, llm.ToolCall{
						ID:   e.ToolCallID,
						Name: e.Name,
						Args: []byte(e.ArgsJSON),
					})
				}
			}
		}
		msgs = append(msgs, llm.Message{
			Role:        llm.Role(m.Role),
			Content:     m.Content,
			Attachments: atts,
			ToolCalls:   toolCalls,
		})
		// After an assistant turn with persisted tool events, emit
		// tool-role messages carrying each result so the model sees
		// its own prior tool context on follow-up turns.
		if m.Role == "assistant" && len(toolCalls) > 0 {
			evs := historyToolEvents[m.ID]
			for _, e := range evs {
				msgs = append(msgs, llm.Message{
					Role:      llm.RoleTool,
					ToolUseID: e.ToolCallID,
					Content:   e.ResultContent,
				})
			}
		}
	}
	msgs = append(msgs, llm.Message{
		Role:        llm.RoleUser,
		Content:     userText,
		Attachments: currentAttachments,
	})
	return msgs
}

// baseSystemPromptStable returns the cache-friendly portion of the
// system prompt: the rules, the repository name, but NOT HEAD or
// recent-state facts. Volatile context (HEAD SHA, recent commits,
// @-mentions) lives in a second system block so it can change per
// turn without invalidating the cached prefix.
func baseSystemPromptStable(label string, toolSpecs []llm.ToolSpec) string {
	prompt := fmt.Sprintf(`You are a concise, accurate assistant for the Git repository %q. Answer general programming questions as well as repository-specific ones.

Rules:
- Prefer short, focused replies. Cite file paths in backticks.
- Ground repository claims in the supplied context. Never invent paths or infer behavior from the repository name. Only quote code or cite line numbers and signatures from files you actually read.
- Check the "Files you were shown" block for @ mentions. Report missing paths explicitly and ask the user to check the spelling.
- Explain changes in ordinary Markdown. When asked for a patch, quote actual patch text in a fenced diff block. Identify partial results. A reference in an earlier message is not evidence of the patch contents.
- If evidence is insufficient, say what is missing and ask for the relevant information rather than guessing.`, label)

	if len(toolSpecs) == 0 {
		return prompt
	}
	prompt += "\n- Use the available tools to gather missing evidence before asking the user. If a search fails, try related terms."
	for _, spec := range toolSpecs {
		switch spec.Name {
		case "read_file":
			prompt += "\n- Use read_file for file contents rather than asking the user to attach a file you can read."
		case "get_diff":
			prompt += "\n- Use get_diff to inspect requested changes when the relevant patch is not already in context."
		}
	}
	return prompt
}

// baselineTree returns a two-level flat listing of the repo: the top
// level, then one level deeper for each top-level directory. Format is
// one line per directory, prefixed with its path, so the model can
// reference real paths instead of inventing plausible-looking ones.
//
// Two-level was chosen deliberately: depth=1 (top only) left Gemma
// guessing at everything under `internal/`; depth=3+ explodes on
// monorepos. Level 2 catches the vast majority of paths a user would
// @-mention in a chat without blowing the context window.
//
// Example output (git-chat's own repo):
//
//	/ (files: Makefile, README.md, go.mod, go.sum)
//	cmd/ (dirs: git-chat/)
//	docs/ (files: ARCHITECTURE.md)
//	internal/ (dirs: auth/, chat/, repo/, rpc/, storage/)
//	proto/ (dirs: gitchat/)
func (s *Service) baselineTree(ctx context.Context, r *repo.Entry) string {
	maxLines := s.cfgInt(ctx, "GITCHAT_MAX_TREE_LINES", defaultMaxTreeLines)
	maxBytes := s.cfgInt(ctx, "GITCHAT_MAX_TREE_BYTES", defaultMaxTreeBytes)
	rootEntries, _, err := r.ListTree("", "")
	if err != nil || len(rootEntries) == 0 {
		return ""
	}

	var sb strings.Builder
	lines := 0

	// Root line first.
	if line := formatTreeLine("/", rootEntries); line != "" {
		sb.WriteString(line)
		sb.WriteString("\n")
		lines++
	}

	// One level deeper: each top-level directory gets its own line.
	// Gather top-level directory names in the order ListTree returned
	// them (alphabetical — go-git sorts).
	for _, e := range rootEntries {
		if e.Type != gitchatv1.EntryType_ENTRY_TYPE_DIR {
			continue
		}
		if lines >= maxLines || sb.Len() >= maxBytes {
			sb.WriteString("… (tree truncated)\n")
			break
		}
		sub, _, err := r.ListTree("", e.Name)
		if err != nil || len(sub) == 0 {
			continue
		}
		if line := formatTreeLine(e.Name+"/", sub); line != "" {
			sb.WriteString(line)
			sb.WriteString("\n")
			lines++
		}
	}

	return strings.TrimRight(sb.String(), "\n")
}

// formatTreeLine renders one directory's direct children as a compact
// line. Returns an empty string if there's nothing to render.
func formatTreeLine(label string, entries []*gitchatv1.TreeEntry) string {
	var dirs, files []string
	for _, e := range entries {
		switch e.Type {
		case gitchatv1.EntryType_ENTRY_TYPE_DIR:
			dirs = append(dirs, e.Name+"/")
		case gitchatv1.EntryType_ENTRY_TYPE_FILE:
			files = append(files, e.Name)
		}
	}
	if len(dirs) == 0 && len(files) == 0 {
		return ""
	}
	var parts []string
	if len(dirs) > 0 {
		parts = append(parts, "dirs: "+strings.Join(dirs, ", "))
	}
	if len(files) > 0 {
		parts = append(parts, "files: "+strings.Join(files, ", "))
	}
	return fmt.Sprintf("%s (%s)", label, strings.Join(parts, "; "))
}

// overviewDoc looks for the first file on overviewFiles that exists and
// returns its (possibly truncated) content plus the path we found it at.
// Returns empty strings if nothing matches.
func (s *Service) overviewDoc(ctx context.Context, r *repo.Entry) (content, label string) {
	maxBytes := s.cfgInt64(ctx, "GITCHAT_MAX_BASELINE_BYTES", defaultMaxBaselineContextBytes)
	for _, candidate := range overviewFiles {
		resp, err := r.GetFile("", candidate, maxBytes)
		if err != nil || resp.IsBinary || len(resp.Content) == 0 {
			continue
		}
		note := ""
		if resp.Truncated {
			note = "\n\n…[truncated]"
		}
		return string(resp.Content) + note, candidate
	}
	return "", ""
}

// resolveMentions finds @file references in text, fetches matching blobs
// from the repo at HEAD, and returns a formatted block suitable for
// appending to the system prompt.
//
// Crucially, unresolvable mentions are NOT silently dropped — they are
// emitted as explicit "does not exist" notes so the model can tell the
// user that their @-mention missed. When the miss is close to a real
// path (via Levenshtein distance on the whole path), we also inject
// "did you mean …?" hints so the model can propose corrections
// instead of asking the user to re-send blindly.
func (s *Service) resolveMentions(ctx context.Context, r *repo.Entry, text string) string {
	matches := filePattern.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return ""
	}
	perFileBytes := s.cfgInt64(ctx, "GITCHAT_MAX_FILE_BYTES", defaultMaxInjectedFileBytes)
	totalBudget := s.cfgInt(ctx, "GITCHAT_MAX_TOTAL_INJECT", defaultMaxTotalInjectedBytes)
	seen := map[string]struct{}{}
	var blocks []string
	total := 0
	// Lazy: only walk the full file list if at least one @-mention
	// misses. For the common all-hit case, this stays zero cost.
	var allPaths []string
	var allPathsErr error
	var allPathsLoaded bool
	loadAllPaths := func() []string {
		if !allPathsLoaded {
			allPaths, allPathsErr = r.AllFilePaths()
			allPathsLoaded = true
		}
		if allPathsErr != nil {
			return nil
		}
		return allPaths
	}

	for _, m := range matches {
		path := strings.TrimSuffix(m[1], "/")
		if _, dup := seen[path]; dup {
			continue
		}
		seen[path] = struct{}{}
		resp, err := r.GetFile("", path, perFileBytes)
		if err != nil {
			// Negative result with fuzzy suggestions.
			hint := ""
			if suggestions := suggestPaths(path, loadAllPaths()); len(suggestions) > 0 {
				hint = " Did you mean: " + strings.Join(
					backtickEach(suggestions), ", ",
				) + "?"
			}
			blocks = append(blocks, fmt.Sprintf(
				"File: `%s` — NOT FOUND in the repository at HEAD.%s "+
					"Tell the user this path does not exist. If a suggestion "+
					"is offered above, propose it to them — do NOT ask them "+
					"to re-send the same @-mention.",
				path, hint,
			))
			continue
		}
		if resp.IsBinary {
			blocks = append(blocks, fmt.Sprintf(
				"File: `%s` — binary file, contents not shown.",
				path,
			))
			continue
		}
		body := string(resp.Content)
		if total+len(body) > totalBudget {
			blocks = append(blocks, fmt.Sprintf(
				"File: `%s` — skipped: per-turn file injection budget exhausted.",
				path,
			))
			break
		}
		total += len(body)
		truncNote := ""
		if resp.Truncated {
			truncNote = " (truncated)"
		}
		blocks = append(blocks, fmt.Sprintf("File: `%s`%s\n```\n%s\n```", path, truncNote, body))
	}
	_ = ctx
	return strings.Join(blocks, "\n\n")
}

// suggestPaths ranks `all` by Levenshtein distance from `missing` and
// returns up to 3 closest candidates whose distance is within a
// reasonable threshold. A typo distance <= 3 is always kept; longer
// distances only count if they're under a third of the missing path's
// length (to catch near-hits on long paths). An empty result means no
// candidate was close enough to be worth mentioning.
func suggestPaths(missing string, all []string) []string {
	if len(all) == 0 || missing == "" {
		return nil
	}
	type scored struct {
		path string
		dist int
	}
	var ranked []scored
	threshold := 3
	if lenBased := len(missing) / 3; lenBased > threshold {
		threshold = lenBased
	}
	for _, p := range all {
		d := levenshtein(missing, p)
		if d <= threshold {
			ranked = append(ranked, scored{p, d})
		}
	}
	if len(ranked) == 0 {
		return nil
	}
	sort.Slice(ranked, func(i, j int) bool { return ranked[i].dist < ranked[j].dist })
	if len(ranked) > 3 {
		ranked = ranked[:3]
	}
	out := make([]string, len(ranked))
	for i, r := range ranked {
		out[i] = r.path
	}
	return out
}

// levenshtein is the classic edit-distance algorithm, two-row variant
// to keep allocations flat. Good enough for ~100-1000 file lists; we
// call it on the slow path only (when an @-mention has already missed).
func levenshtein(a, b string) int {
	if a == b {
		return 0
	}
	la, lb := len(a), len(b)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}
	prev := make([]int, lb+1)
	curr := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		curr[0] = i
		for j := 1; j <= lb; j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			curr[j] = min(
				prev[j]+1,      // deletion
				curr[j-1]+1,    // insertion
				prev[j-1]+cost, // substitution
			)
		}
		prev, curr = curr, prev
	}
	return prev[lb]
}

// backtickEach wraps each string in backticks for markdown emphasis.
func backtickEach(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = "`" + s + "`"
	}
	return out
}
