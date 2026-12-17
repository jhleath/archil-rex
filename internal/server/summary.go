package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/jhleath/archil-rex/internal/api"
)

// summaryScript runs in the sandbox and reads Claude Code's most recent
// transcript. Claude names the conversation itself (ai-title); its last reply
// usually says what it did.
const summaryScript = `
import glob, json, os
fs = sorted(glob.glob("/root/.claude/projects/*/*.jsonl"), key=os.path.getmtime)
out = {}
def text(content):
    if isinstance(content, str):
        return content.strip()
    if isinstance(content, list):
        return "\n".join(x.get("text", "") for x in content if isinstance(x, dict) and x.get("type") == "text").strip()
    return ""
if fs:
    f = fs[-1]
    cost = {}
    for line in open(f, errors="replace"):
        try:
            d = json.loads(line)
        except Exception:
            continue
        t = d.get("type")
        if d.get("isSidechain") or d.get("isMeta"):
            continue
        if t == "ai-title":
            out["title"] = d.get("aiTitle") or out.get("title")
        elif t == "last-prompt":
            out["last_prompt"] = (d.get("lastPrompt") or "")[:2000]
        elif t == "cost-state":
            cost = d
        elif t == "user":
            s = text(d.get("message", {}).get("content"))
            if s and not s.startswith("<") and "first_prompt" not in out:
                out["first_prompt"] = s[:2000]
        elif t == "assistant":
            s = text(d.get("message", {}).get("content"))
            if s:
                out["last_reply"] = s[-3000:]
    out["cost_usd"] = cost.get("totalCostUSD") or 0
    out["lines_added"] = cost.get("totalLinesAdded") or 0
    out["lines_removed"] = cost.get("totalLinesRemoved") or 0
print(json.dumps(out))
`

// summarize reads a summary from a backend's sandbox, which must be awake.
func (m *Manager) summarize(ctx context.Context, b *Backend) (*api.Summary, error) {
	cmd := exec.CommandContext(ctx, m.cfg.SSH, "-T", "-o", "BatchMode=yes", "--", m.prov.SSHDestination(b.Name), "python3 -")
	cmd.Stdin = strings.NewReader(summaryScript)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("summarizing %s: %w: %s", b.Name, err, strings.TrimSpace(stderr.String()))
	}
	var s api.Summary
	if err := json.Unmarshal(out, &s); err != nil {
		return nil, fmt.Errorf("summarizing %s: %w", b.Name, err)
	}
	s.UpdatedAt = time.Now().UTC()
	return &s, nil
}

// refreshSummary reads and saves a backend's summary.
func (m *Manager) refreshSummary(ctx context.Context, b *Backend) error {
	s, err := m.summarize(ctx, b)
	if err != nil {
		return err
	}
	m.mu.Lock()
	b.Summary = s
	m.save()
	m.mu.Unlock()
	return nil
}

// summarizeLater refreshes a backend's summary once Claude has been quiet
// for a little while.
func (m *Manager) summarizeLater(b *Backend) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sumTimer != nil {
		b.sumTimer.Stop()
	}
	b.sumTimer = time.AfterFunc(10*time.Second, func() {
		m.mu.Lock()
		gone := m.backends[b.Name] != b || b.Archived
		m.mu.Unlock()
		if gone {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := m.refreshSummary(ctx, b); err != nil {
			m.log.Warn("summary", "backend", b.Name, "err", err)
		}
	})
}
