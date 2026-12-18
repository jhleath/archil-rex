<p align="center">
  <img src="docs/images/logo.png" width="300" alt="Rex's dinosaur peeking out of an Archil sandbox, saying ⌘N!">
</p>

# archil-rex

**Press ⌘N. Get a fresh cloud computer with Claude Code already running in it.**

<p align="center">
  <img src="docs/images/demo.gif" width="820" alt="The rex-dispatch dashboard: a new session appears, one is forked, and an archived one is found by typing what it was about and reopened">
</p>

`archil-rex` turns [Rex](https://www.superlogical.com/rex) into a launcher for
cloud sandboxes. Every new session gets its own [Archil](https://archil.com)
sandbox, a whole machine set up the way you like, with Claude Code open and
signed in.

- 💤 **Pay only while Claude is working.** A session's sandbox pauses by
  itself as soon as nothing is running in it, and wakes where it left off
  when you type. Ten sessions open all day cost what their busy minutes cost.
- 📈 **Never run out of room.** Disk space grows as you use it, with no
  volume to size. Need more CPU? Open another session: each one is its own
  machine, so ten Claudes don't share one laptop, or step on each other.
- 🗂️ **Close sessions without worrying.** A closed session is archived, not
  deleted. Type what you were doing ("the slow reports query") and the
  dashboard finds it and picks it up where it left off, conversation and all.

And: install your tools and clone your repos into a template once, and every
session starts as a copy of it. Press `^F` to fork a session into two.
Nothing to copy-paste: you sign in by clicking links.

## Get started in about 3 minutes

You need [Rex](https://www.superlogical.com/rex) and an
[Archil](https://archil.com) account.

**1. Sign in to Archil on your computer.**

```sh
npm install -g archil
archil login
```

**2. Install archil-rex.** This makes a small sandbox called `rex-dispatch`
and runs archil-rex in it.

```sh
curl -fsSL https://raw.githubusercontent.com/jhleath/archil-rex/main/install.sh | sh
```

**3. Add it to Rex.** Choose **Add Host…** and enter:

```
ssh://rex-dispatch.archil
```

**4. Open the `rex-dispatch` session on that host.** It walks you through the
rest:

<p align="center">
  <img src="docs/images/setup.png" width="700" alt="First-run setup: sign in to Archil, build the template, sign in to Claude">
</p>

- ✅ Approve a link to let it make sandboxes for you.
- ✅ Wait a couple of minutes while it builds your template.
- ✅ Sign in to Claude.

**5. Press ⌘N.** 🎉

## The dashboard

The `rex-dispatch` session is your control room. Press **Tab** to switch
between **Sandboxes** and **Settings**.

**Sandboxes** lists every session, with the title Claude gave it, whether its
machine is running or paused, and whether Claude is working, waiting on you,
or done. Select one to see what you asked for, Claude's latest reply, what
it cost, and how many lines it changed.

The dashboard opens on a search box. Type what you're looking for and it
ranks every session, open or archived, by its summary and what you asked.
Type something new instead, press Enter, and Claude starts on it in a fresh
sandbox.

| Key | What it does |
| --- | --- |
| type | Find a session by what it was about |
| `↑` `↓` | Select a session |
| `enter` | Switch Rex to the selected session, or reopen it if it's archived, with Claude picking up where it left off. If nothing matches, start a new session with what you typed as Claude's first message |
| `^N` | Start a new session with what you typed as Claude's first message |
| `^F` | Fork a session: a copy of its sandbox, conversation and all, as a new session |
| `^A` | Archive a session now: pause it and take it out of Rex |
| `^S` | Summarize a session again |
| `^X` | Delete a session and its sandbox |
| `^O` | List archived sessions too |
| `^T` | Open the template |

**Settings** is where you sign in to Claude again, and choose how many spare
sandboxes to keep warm so ⌘N is instant.

<p align="center">
  <img src="docs/images/settings.png" width="700" alt="The Settings view">
</p>

### Make the template yours

Press `t` and Claude opens *inside the template*. Tell it what you want every
session to start with:

> Install Go and Node, clone my repos into ~/code, and set up the GitHub CLI.

Exit Claude when you're done. Every session from then on starts with those
changes.

> **Heads up:** anything in the template, credentials included, is copied
> into every sandbox. For GitHub, use a
> [fine-grained token](https://github.com/settings/personal-access-tokens)
> limited to the repos you need.

## How sleeping works

- **Idle sandboxes pause.** When nobody has typed into a session for 5
  minutes and Claude isn't working, its sandbox is paused. The session stays
  in Rex.
- **Typing wakes it up.** A paused sandbox resumes with everything exactly
  as it was, and what you typed arrives once it's up. Only looking at a
  session doesn't wake it, so a Mac reconnecting in its sleep wakes nothing;
  but switching to a session within a couple of minutes of typing elsewhere
  starts waking it right away.
- **Claude at work keeps its sandbox awake.** That includes the background
  commands it starts. rex-dispatch can tell because Claude Code reports its
  status to Rex with the
  [Program Status Protocol](https://www.superlogical.com/rex/docs/build/program-status).
- **When you're done, exit Claude.** That closes the session and archives its
  sandbox: it's paused, and listed in the dashboard to reopen. Press `x` to
  delete it for good.
- **The dispatcher sleeps too.** The `rex-dispatch` sandbox pauses 30 minutes
  after Rex disconnects. It wakes in a few seconds the next time Rex
  connects. To change the wait, set `REX_DISPATCH_IDLE_SECONDS` when you
  install.

## FAQ

**Do I need an Archil API key?**
No. You approve a sign-in link, and rex-dispatch gets its own key, named "CLI
on rex-dispatch". You can revoke it in the Archil console at any time.

**What does it run on?**
rex-dispatch lives in one small sandbox (1 vCPU, 2 GB) in your Archil
account, in the region your Archil CLI uses. Your sessions are sandboxes
forked from your template.

**Can I run it on my own machine instead?**
Yes. Run `make && ./rex-dispatch`, then add `~/.local/state/rex-dispatch/rex.sock`
as a host in Rex. Your sessions still run in sandboxes, but you can only reach
them from that machine.

**Is it secure?**
- Only you can reach rex-dispatch: Rex connects to it over ssh, through your
  Archil account.
- Its sockets are readable only by their owner.
- Your Claude token is stored in rex-dispatch's state directory (mode 0600)
  and in each sandbox, at `/etc/profile.d/claude-code-token.sh`.

**Does it work with everything in Rex?**
Each sandbox runs a real Rex server, so tabs, splits, and restoring sessions
all work as usual. rex-dispatch sits in the middle and sends each request to
the sandbox it belongs to.

## How it works

```
 Rex app ──ssh──► rex-dispatch ──┬──► lobby (holds the dashboard)
                                 ├──► sandbox A: Rex server, session 1
                                 ├──► sandbox B: Rex server, session 2
                                 └──► sandbox C: a spare, ready for the next ⌘N
```

Rex clients talk to a server over two WebSockets: one for control messages
and one for terminal bytes. rex-dispatch speaks both:

- **Requests about a session** go to the sandbox that holds it, over ssh.
- **Requests about the server as a whole** go to the *lobby*, a private Rex
  server that also holds the dashboard.
- **⌘N** takes a spare sandbox, or forks a new one from the template, and
  opens the session there.
- **Terminal streams** are spliced straight through to the right sandbox.
- **Session lists** come from rex-dispatch's own records, so listing your
  sessions doesn't wake every sandbox.

<details>
<summary><b>All the options</b></summary>

| Flag | Default | |
| --- | --- | --- |
| `-template` | `rex-dispatch-template` | Sandbox new sessions are forked from |
| `-spares` | `1` | Spare sandboxes to keep ready (also in Settings) |
| `-on-close` | `archive` | What happens to a closed session's sandbox: `archive` (pause it and list it to reopen), `delete`, `pause`, or `keep` |
| `-idle-pause` | `15m` | Pause a sandbox after this long without input, counted from when Claude last finished working (`0`: never) |
| `-idle-timeout` | `10m` | Disconnect from a sandbox nobody is using after this long |
| `-keep-awake` | `true` | Keep a sandbox awake while a program in it reports that it's working |
| `-session-command` | `claude` | What a new session runs; the tab closes when it exits |
| `-dashboard` | `true` | Show the `rex-dispatch` session |
| `-listen` | `STATE_DIR/rex.sock` | Socket Rex connects to |
| `-address` | the `-listen` socket | What the dashboard says to enter in Add Host… |
| `-state-dir` | `~/.local/state/rex-dispatch` | State, sockets, and the lobby |
| `-archil` | `archil` | The Archil CLI |
| `-archil-profile` | | Archil profile to use |
| `-rex` | `rex` | Rex binary for the lobby |

</details>

<details>
<summary><b>Hacking on it</b></summary>

| | |
| --- | --- |
| `cmd/rex-dispatch` | The command: flags and subcommands |
| `internal/server` | The dispatcher; [`doc.go`](internal/server/doc.go) is a map of it |
| `internal/dashboard` | The dashboard |
| `internal/api` | What the dashboard and the server say to each other |
| `internal/archil` | The Archil CLI: fork, wake, pause, delete |
| `internal/helper` | What runs inside the template: Claude sign-in, and opening Claude there |
| `internal/banner` | The banner |
| `install.sh`, `scripts/server-install.sh` | The installer |

`make` builds it, `make test` tests it, and `make dist` builds the release
binaries. `scripts/screenshots/make.sh` regenerates the screenshots in this
README.

</details>

## Status

**Experimental.** Rex's client protocol isn't a published, stable interface.
rex-dispatch is built against what Rex sends today, API revisions 24 through
41, and may need changes as Rex evolves. Issues and pull requests are welcome.

## License

MIT. See [LICENSE](LICENSE).
