# archil-rex

Every [Rex](https://www.superlogical.com/rex) session in an
[Archil](https://archil.com) sandbox of its own, with Claude Code running.

`rex-dispatch` is a small server that Rex connects to like any other host.
Press ⌘N on it and you get a new session in a fresh sandbox, copied from a
template that has Rex, Claude Code, and whatever else you put there. Exit
Claude and the sandbox goes away. Sandboxes pause when nothing is happening
in them, and wake when you come back.

```
 Rex app ──ssh──► rex-dispatch ──┬──► lobby (a Rex server for the dashboard)
                                 ├──► sandbox A: Rex server, session 1
                                 ├──► sandbox B: Rex server, session 2
                                 └──► sandbox C: spare, ready for the next ⌘N
```

## Install

You need Rex, and the Archil CLI signed in to your account:

```sh
npm install -g archil
archil login
```

Then run:

```sh
curl -fsSL https://raw.githubusercontent.com/jhleath/archil-rex/main/install.sh | sh
```

This makes one small, always-on sandbox called `rex-dispatch` (1 vCPU, 2 GB)
and runs rex-dispatch in it. Run it again to update.

In Rex, choose **Add Host…** and enter `ssh://rex-dispatch.archil`. Open the
**rex-dispatch** session on that host, and follow the three steps there:

1. **Sign in to Archil.** rex-dispatch makes sandboxes with your account.
   It shows a link; approve it in the Archil console. That creates an API key
   named "CLI on rex-dispatch", which you can revoke at any time. There's no
   key to copy.
2. **Build the template.** This starts by itself and takes a couple of
   minutes. If you already have a template from an earlier install, it's
   reused.
3. **Sign in to Claude.** Open the link, paste the code. This makes a
   long-lived token that every sandbox starts with.

Then press ⌘N.

### Running it on your own machine instead

```sh
make
./rex-dispatch
```

In Rex, choose **Add Host…** and paste `~/.local/state/rex-dispatch/rex.sock`.
The same steps appear in the rex-dispatch session. Sessions keep running when
your laptop sleeps, but you can only reach them from that laptop.

## The dashboard

Besides your own sessions, the host lists one more, `rex-dispatch`, with a
dashboard in it. Press **Tab** to switch between its two views.

**Sandboxes** lists every session: the title Claude gave it, whether its
machine is running or paused, and what Claude is doing (working, waiting on
you, idle). Below the list is a summary of the selected session: what you
asked, Claude's last reply, cost, and lines changed.

| Key | |
| --- | --- |
| `↑` `↓` | Select |
| `/` | Search sessions, summaries included |
| `a` | Archive: pause the sandbox and hide the session from Rex |
| `r` | Restore an archived session |
| `x` | Delete a session and its sandbox |
| `s` | Refresh the summary |
| `t` | Open the template |

**Settings** signs you in to Claude again, or out, opens the template, and
changes how many spare sandboxes are kept ready.

### The template

Press `t` to open the template sandbox, in the dashboard's terminal, with
Claude running in it. Ask it for what every session should start with: tools,
languages, repositories, dotfiles. Exit Claude to get back. The template is
then paused and the spares are replaced, so the next ⌘N has your changes.

Credentials you add to the template are copied into every sandbox. For
GitHub, use a fine-grained token limited to the repositories you need.

## Sleeping and waking

- A session's sandbox is **paused** when nobody has typed into it for
  `-idle-pause` (5 minutes) and nothing in it reports that it's working.
- **Claude Code keeps it awake** while it runs a turn, and while background
  shells it started are still running. It reports this to Rex with the
  [Program Status Protocol](https://www.superlogical.com/rex/docs/build/program-status),
  and rex-dispatch watches it.
- The session stays in Rex while its sandbox is paused. **Typing into it
  resumes the sandbox**, in a few seconds, where it left off.
- Programs that don't report their status, such as a dev server you started
  yourself, don't keep a sandbox awake.
- **Exiting Claude** closes the session and deletes its sandbox (see
  `-on-close`). To keep one for later, archive it instead.

## How it works

Rex clients talk to a server over two WebSockets: a control socket
(`/api/control`: JSON requests, responses and events) and a data socket
(`/api/data`: the terminal's bytes). rex-dispatch speaks both:

- **Requests about a session** (keys, resizes, tabs, splits, screen reads)
  go to the sandbox that holds the session, over an ssh forward to the Rex
  server running there.
- **Requests about the server as a whole** (its version, keymap, status) go
  to the *lobby*, a private Rex server rex-dispatch runs alongside itself,
  which also holds the dashboard.
- **Creating a session** takes a spare sandbox (or forks a new one) and
  creates the session there.
- **Terminal data** is spliced straight through: rex-dispatch notes which
  sandbox issued each data ticket and connects the stream to it.
- **Listing sessions** answers from rex-dispatch's own records, so listing
  doesn't wake every sandbox.

Each sandbox runs a real Rex server, so everything Rex does works as usual.

## Options

| Flag | Default | |
| --- | --- | --- |
| `-template` | `rex-dispatch-template` | Sandbox new sessions are forked from |
| `-spares` | `1` | Spare sandboxes to keep ready, so ⌘N is instant (also in Settings) |
| `-on-close` | `delete` | What to do with a closed session's sandbox: `delete`, `pause`, or `keep` |
| `-idle-pause` | `5m` | Pause a sandbox after this long without input while nothing in it works (`0`: never) |
| `-idle-timeout` | `10m` | Disconnect from a sandbox nobody is using after this long |
| `-keep-awake` | `true` | Keep a sandbox awake while a program in it reports it is working |
| `-session-command` | `claude` | What a new session's first tab runs; the tab closes when it exits |
| `-dashboard` | `true` | List the `rex-dispatch` dashboard session |
| `-listen` | `STATE_DIR/rex.sock` | Socket Rex connects to |
| `-address` | the `-listen` socket | What the dashboard tells people to enter in Add Host… |
| `-state-dir` | `~/.local/state/rex-dispatch` | State, sockets, and the lobby |
| `-archil` | `archil` | The Archil CLI |
| `-archil-profile` | | Archil profile to use |
| `-rex` | `rex` | Rex binary for the lobby |

## Security

- Anyone who can open rex-dispatch's socket can run programs in every
  sandbox, so it is readable only by its owner. When it runs in a sandbox,
  reaching it takes ssh access to that sandbox, which Archil grants to your
  account.
- The Archil API key rex-dispatch uses is its own, made when you approve its
  sign-in, and lives only in the `rex-dispatch` sandbox.
- The Claude token is kept in `STATE_DIR/setup.json` (mode 0600), and in
  each sandbox at `/etc/profile.d/claude-code-token.sh`.
- The dashboard talks to rex-dispatch over `STATE_DIR/http.sock`, which is
  also readable only by its owner.

## Code

| | |
| --- | --- |
| `cmd/rex-dispatch` | The command: flags, and its subcommands |
| `internal/server` | The Rex server that sends each session to its own sandbox; [`doc.go`](internal/server/doc.go) is a map of it |
| `internal/dashboard` | The dashboard in the `rex-dispatch` session, and `rex-dispatch status` |
| `internal/api` | What the dashboard and the server say to each other |
| `internal/archil` | The Archil CLI: fork, wake, pause, delete |
| `internal/helper` | What runs inside the template: Claude sign-in, and opening Claude there |
| `internal/banner` | The block-letter banner |
| `install.sh`, `scripts/server-install.sh` | The hosted install |

`make` builds it, `make test` tests it, and `make dist` builds release binaries.

## Status

Experimental. Rex's client protocol is not a published, stable interface;
rex-dispatch was written against what Rex sends today (API revisions 24
through 41) and may need changes as Rex evolves.
