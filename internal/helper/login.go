package helper

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/creack/pty"

	"github.com/jhleath/archil-rex/internal/banner"
	"github.com/jhleath/archil-rex/internal/progress"
)

// RunLogin is `rex-dispatch login`, run inside the template from the settings
// tab: sign in to Claude (again), and save the token for every sandbox.
func RunLogin(args []string) int {
	fmt.Print(banner.Text())
	if readInstalledToken() != "" {
		fmt.Print("  You're signed in to Claude. Signing in again replaces the token every sandbox uses.\n\n")
	}
	for {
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
			time.Sleep(3 * time.Second)
			return 1
		}
		_ = answerFirstRunLocal()
		fmt.Print("\n  \x1b[32m✓ Signed in.\x1b[0m New sessions start signed in, and open ones get the new token.\n")
		time.Sleep(2 * time.Second)
		return 0
	}
}

// templateLogin runs `claude setup-token` in a wide pseudo-terminal of its
// own, so its link and token come out on one line each, and asks the person
// for the code in plain text.
func templateLogin() (string, error) {
	fmt.Print("  First, sign in to Claude. This makes a long-lived token for your sandboxes.\n\n")
	cmd := exec.Command("claude", "setup-token")
	cmd.Env = os.Environ()
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: 4000, Rows: 50})
	if err != nil {
		return "", fmt.Errorf("starting claude setup-token: %w", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		f.Close()
	}()

	var outMu sync.Mutex
	var outBuf bytes.Buffer
	text := func() string {
		outMu.Lock()
		defer outMu.Unlock()
		return outBuf.String()
	}
	chunks := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		buf := make([]byte, 32<<10)
		for {
			n, err := f.Read(buf)
			if n > 0 {
				outMu.Lock()
				outBuf.Write(buf[:n])
				outMu.Unlock()
				select {
				case chunks <- struct{}{}:
				default:
				}
			}
			if err != nil {
				close(done)
				return
			}
		}
	}()
	waitFor := func(match func(string) string, timeout time.Duration) (string, error) {
		deadline := time.After(timeout)
		for {
			if v := match(text()); v != "" {
				return v, nil
			}
			select {
			case <-chunks:
			case <-done:
				if v := match(text()); v != "" {
					return v, nil
				}
				return "", errors.New("claude setup-token exited: " + screenTail(text(), 300))
			case <-deadline:
				return "", errors.New("timed out waiting for claude setup-token")
			}
		}
	}

	var link string
	err = progress.Run("Starting Claude's sign-in", func() (err error) {
		link, err = waitFor(func(s string) string { return oauthURLPattern.FindString(s) }, time.Minute)
		return err
	})
	if err != nil {
		return "", err
	}
	fmt.Println()
	fmt.Printf("  1. Open this link (⌘-click it) and sign in:\n\n     \x1b[4m%s\x1b[0m\n\n", link)
	// Ask until there's a code: an Enter pressed while waiting for the link
	// is still in the input, and shouldn't count as an answer.
	in := bufio.NewReader(os.Stdin)
	var code string
	for code == "" {
		fmt.Print("  2. Paste the code it shows you here (or q to stop): ")
		line, err := in.ReadString('\n')
		if err != nil {
			return "", err
		}
		code = strings.TrimSpace(line)
	}
	if code == "q" || code == "Q" {
		return "", errStopped
	}
	// Type the code, pause, then press Enter: Claude would take a burst of
	// input as a paste and swallow the Enter.
	_, _ = io.WriteString(f, code)
	time.Sleep(500 * time.Millisecond)
	_, _ = io.WriteString(f, "\r")
	fmt.Println()
	check := progress.Start("Checking the code")
	result, err := waitFor(func(s string) string {
		plain := strings.Join(strings.Fields(ansiPattern.ReplaceAllString(s, " ")), " ")
		if i := strings.LastIndex(plain, "OAuth error:"); i >= 0 {
			msg := plain[i:]
			if j := strings.Index(msg, " Press Enter"); j >= 0 {
				msg = msg[:j]
			}
			return "error:" + msg
		}
		if t := TokenPattern.FindString(ansiPattern.ReplaceAllString(s, "")); t != "" {
			return "token:" + t
		}
		return ""
	}, 2*time.Minute)
	if err == nil && strings.HasPrefix(result, "error:") {
		err = errors.New(strings.TrimPrefix(result, "error:"))
	}
	if err != nil {
		check.Fail(err)
		return "", err
	}
	check.Done()
	return strings.TrimPrefix(result, "token:"), nil
}

// screenTail turns terminal output into the last n characters of plain text.
func screenTail(text string, n int) string {
	t := strings.TrimSpace(ansiPattern.ReplaceAllString(text, " "))
	t = strings.Join(strings.Fields(t), " ")
	if len(t) > n {
		t = "…" + t[len(t)-n:]
	}
	return t
}
