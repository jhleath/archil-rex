# rex-dispatch

Every [Rex](https://www.superlogical.com/rex) session in a sandbox of its own.

rex-dispatch is a small server that Rex connects to like any other host. When
you press ⌘N on it, it forks a fresh [Archil](https://archil.com) sandbox
from a template that has Rex and Claude Code installed, and opens the session
there. Close the session and the sandbox goes away. Sessions survive your
laptop sleeping, and the sandboxes pause on their own when nothing is
happening in them.

```
 Rex app ──► rex-dispatch ──┬──► lobby (a local Rex server with no sessions)
                            ├──► sandbox A: Rex server, session 1
                            ├──► sandbox B: Rex server, session 2
                            └──► sandbox C: spare, ready for the next ⌘N
```

## How it works

Rex clients talk to a server over two WebSockets: a control socket
(`/api/control`, JSON requests, responses and events) and a data socket
(`/api/data`, the terminal's bytes). rex-dispatch speaks both:

- **Requests about a session** (keys, resizes, tabs, splits, screen reads)
  go to the sandbox that holds the session.
- **Requests about the server as a whole** (its version, keymap, status) go
  to the *lobby*, a private Rex server rex-dispatch runs alongside itself.
- **Creating a session** takes a spare sandbox (or forks a new one) and
  creates the session there.
- **Terminal data** is spliced straight through: rex-dispatch notes which
  sandbox issued each data ticket and connects the stream to it.
- **Listing sessions** answers from rex-dispatch's own records, so listing
  doesn't wake every sandbox.

Each sandbox runs a real Rex server, so everything Rex does works as usual,
including restoring sessions and resuming Claude Code.

### Sleeping and waking

Archil pauses a sandbox after a while with no connections into it (30
minutes for the template made below). A paused sandbox is frozen, not
stopped: everything picks up where it was when it wakes.

- While a Rex client has a session open, rex-dispatch stays connected to its
  sandbox, so it stays awake.
- When nothing has used a sandbox for `-idle-timeout` (10 minutes),
  rex-dispatch disconnects, and Archil pauses it later.
- **While Claude Code is working**, the sandbox stays awake even with no
  client connected. Claude Code reports its state to Rex with the
  [Program Status Protocol](https://www.superlogical.com/rex/docs/build/program-status),
  and rex-dispatch watches it. Once Claude is done, or waiting on you, the
  sandbox is let go. Turn this off with `-keep-awake=false`.
- Opening the session again wakes the sandbox.

Programs that don't report their status, such as a dev server you started
yourself, don't keep a sandbox awake.

## Setup

You need the [Archil CLI](https://archil.com), signed in, and Rex.

1. **Make the template sandbox.** This installs Rex and Claude Code in a new
   sandbox and runs the Rex server as a sandbox service:

   ```sh
   scripts/make-template.sh            # makes rex-claude-template
   ```

2. **Build and run rex-dispatch:**

   ```sh
   go build -o rex-dispatch .
   ./rex-dispatch
   ```

3. **Sign in to Claude.** Open <http://127.0.0.1:7298> and press
   **Sign in to Claude**. rex-dispatch runs `claude setup-token` in the
   template, which makes a long-lived token for machines like these, and
   installs it so every new session starts signed in.

4. **Add the host to Rex.** In Rex, choose **Add Host…** and paste the
   socket path the setup page shows (by default
   `~/.local/state/rex-dispatch/rex.sock`). Press ⌘N on that host.

## Options

| Flag | Default | |
| --- | --- | --- |
| `-template` | `rex-claude-template` | Sandbox new sessions are forked from |
| `-spares` | `1` | Spare sandboxes to keep ready, so ⌘N is instant |
| `-on-close` | `delete` | What to do with a closed session's sandbox: `delete`, `pause`, or `keep` |
| `-idle-timeout` | `10m` | Disconnect from an unused sandbox after this long |
| `-keep-awake` | `true` | Keep a sandbox awake while a program in it reports it is working |
| `-http` | `127.0.0.1:7298` | Setup page address (empty turns it off) |
| `-listen` | `STATE_DIR/rex.sock` | Socket Rex connects to |
| `-state-dir` | `~/.local/state/rex-dispatch` | State, sockets, and the lobby |
| `-archil-profile` | | Archil profile to use |
| `-rex` | `rex` | Rex binary for the lobby |

## Security

Anyone who can open rex-dispatch's socket can run programs in every sandbox,
so it is created readable only by you. The setup page listens on
`127.0.0.1` only, and refuses requests from other web pages. The Claude
token is kept in `STATE_DIR/setup.json` (mode 0600) and in the template at
`/etc/profile.d/claude-code-token.sh`.

## Status

Experimental. Rex's client protocol is not a published, stable interface;
rex-dispatch was written against what Rex sends today (API revisions 24
through 41) and may need changes as Rex evolves.
