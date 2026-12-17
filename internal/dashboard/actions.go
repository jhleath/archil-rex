package dashboard

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/jhleath/archil-rex/internal/api"
	"github.com/jhleath/archil-rex/internal/banner"
	"github.com/jhleath/archil-rex/internal/progress"
)

// These run in the dashboard's terminal in place of the dashboard, and return
// to it when they finish.

// archilLogin signs rex-dispatch in to Archil, in this terminal.
func archilLogin(client *api.Client, archil []string) {
	if len(archil) == 0 {
		archil = []string{"archil"}
	}
	fmt.Print(banner.Text())
	fmt.Print("  Signing in to Archil. Open the link below and approve it.\n\n")
	cmd := exec.Command(archil[0], append(archil[1:], "login", "--no-browser")...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err := cmd.Run()
	if err == nil {
		fmt.Println()
		err = progress.Run("Letting rex-dispatch reach your sandboxes", func() error {
			return client.Post(api.ArchilSignedInPath, nil, nil)
		})
	}
	if err != nil {
		fmt.Printf("\n  \x1b[31m%v\x1b[0m\n  Going back in a moment.\n", err)
		time.Sleep(5 * time.Second)
		return
	}
	fmt.Print("\n  \x1b[32m✓ Signed in to Archil.\x1b[0m\n")
	time.Sleep(time.Second)
}

// openTemplate connects this terminal to the template sandbox until the
// person leaves it, then asks rex-dispatch to refresh the spares.
func openTemplate(client *api.Client, what string) {
	fmt.Print(banner.Text())
	var r api.TemplateOpen
	err := progress.Run("Waking the template", func() error {
		return client.Post(api.TemplateOpenPath+"?for="+what, nil, &r)
	})
	if err != nil {
		time.Sleep(5 * time.Second)
		return
	}
	cmd := exec.Command(r.SSH, "-tt", "--", r.Dest, "bash -lc "+shellQuote(r.Command))
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Printf("\r\n%v\r\n", err)
		time.Sleep(2 * time.Second)
	}
	_ = client.Post(api.TemplateClosedPath, nil, nil)
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
