// Package server is rex-dispatch's Rex server: Rex clients connect to it as
// they would to any host, and it opens each session in an Archil sandbox of
// its own.
//
// The files, roughly in the order a request meets them:
//
//   - server.go: Run, which starts the lobby and serves the sockets.
//   - protocol.go: the messages of Rex's control protocol.
//   - control.go: a client's control connection, and where each request goes.
//   - keepalive.go: pinging clients, and closing those that went away.
//   - upstream.go: a connection to one sandbox's Rex server, for one client.
//   - data.go: terminal streams, spliced to the sandbox that issued them.
//   - rexclient.go: a plain Rex client, for the dispatcher's own requests.
//   - pool.go: every sandbox (a "backend"), the spares, and saved state.
//   - backend.go: one backend: waking it, and the ssh forward to it.
//   - watch.go: what programs in a backend report, such as Claude working.
//   - idle.go: pausing backends nobody is using, and waking them.
//   - sessions.go: archiving, restoring and deleting sessions.
//   - summary.go: what Claude did in a backend, for the dashboard.
//   - dashboard.go: the rex-dispatch session, which runs the dashboard.
//   - statusapi.go, settings.go: the status socket the dashboard uses.
//   - onboarding.go: first-run setup, including building the template.
//   - template.go: opening the template from the dashboard.
//   - claude.go: the Claude token every sandbox starts with.
package server
