// Package helper is what rex-dispatch runs inside the template sandbox: the
// dispatcher copies itself there, and the dashboard runs it over ssh to sign
// in to Claude (`rex-dispatch login`) or to open Claude in the template
// (`rex-dispatch template-session`).
package helper

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"syscall"
	"time"

	"github.com/jhleath/archil-rex/internal/banner"
)

// TokenProfilePath is where a sandbox keeps Claude's long-lived token.
const TokenProfilePath = "/etc/profile.d/claude-code-token.sh"

var (
	oauthURLPattern = regexp.MustCompile(`https://claude\.(?:ai|com)/[^\s\x07\x1b"']+`)
	// TokenPattern matches a Claude Code long-lived token.
	TokenPattern = regexp.MustCompile(`sk-ant-oat[0-9]{2}-[A-Za-z0-9_\-]{20,}`)
	ansiPattern  = regexp.MustCompile(`\x1b\[[0-9;?<>=]*[a-zA-Z~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[=>()][0-9A-Za-z]?`)
)

const (
	// Path is where the dispatcher installs this program in the template.
	Path           = "/usr/local/bin/rex-dispatch"
	ClaudeConfig   = "/root/.claude.json"
	templatePrompt = `You are running inside the rex-dispatch *template* sandbox, an Archil sandbox that every new Rex session is forked from. Anything you install, configure, or clone here (outside /tmp) is copied into every future session's sandbox. The person opened this session to customize that starting point.

Help them set it up. Typical requests:
- Install languages and tools (apt, language installers, CLIs).
- Clone their repositories into ~/code. New sessions start in /root, so mention where repos live.
- Set up git identity and GitHub access. Every future sandbox gets a copy of any credential stored here, so recommend a fine-grained GitHub personal access token limited to the repositories they need, and set it up with ` + "`gh auth login --with-token`" + ` rather than a broad token or an SSH key for their whole account. Never print secrets back, and keep them out of shell history.
- Shell configuration, dotfiles, editor settings.

Keep the template tidy: clean package caches when you're done with a big install, and don't leave large temporary files behind, since every fork carries them. When they're finished, tell them to exit Claude (/exit, or Ctrl-D) to return to the sandboxes table; new sessions include the changes within a few seconds of that.`
)

// RunTemplateSession is `rex-dispatch template-session`, run inside the
// template: sign in to Claude if needed, then open Claude to customize the
// template.
func RunTemplateSession(args []string) int {
	fmt.Print(banner.Text())
	fmt.Print("  " + "\x1b[1m" + "The template." + "\x1b[0m" + " Changes you make here are copied into every new session.\n\n")
	if os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") == "" {
		if tok := readInstalledToken(); tok != "" {
			os.Setenv("CLAUDE_CODE_OAUTH_TOKEN", tok)
		}
	}
	for os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") == "" {
		tok, err := templateLogin()
		if errors.Is(err, errStopped) {
			return 1
		}
		if err != nil {
			fmt.Printf("\n\x1b[31m%v\x1b[0m\nLet's try again.\n\n", err)
			time.Sleep(time.Second)
			continue
		}
		if err := installToken(tok); err != nil {
			fmt.Printf("\x1b[31mSaving the token: %v\x1b[0m\n", err)
			return 1
		}
		os.Setenv("CLAUDE_CODE_OAUTH_TOKEN", tok)
		fmt.Print("\x1b[32m✓ Signed in.\x1b[0m New sessions will start signed in too.\n\n")
	}
	if err := answerFirstRunLocal(); err != nil {
		fmt.Printf("Couldn't pre-answer Claude's first-run questions: %v\n", err)
	}
	claude, err := exec.LookPath("claude")
	if err != nil {
		claude = "/root/.local/bin/claude"
	}
	argv := []string{"claude", "--append-system-prompt", templatePrompt}
	if err := syscall.Exec(claude, argv, os.Environ()); err != nil {
		fmt.Printf("Starting Claude: %v\n", err)
		return 1
	}
	return 0
}

var errStopped = errors.New("stopped")
