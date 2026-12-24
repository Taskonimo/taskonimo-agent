# taskonimo-agent

A small program for your own computer. It takes the tasks you give to an agent in
[Taskonimo](https://app.taskonimo.com) and starts your own Claude Code on them.

- It only makes outgoing requests to your Taskonimo server. It opens no port.
- It starts the `claude` program you installed and signed in to. It never reads, stores or sends your
  credentials for Claude or for Git.
- Every task is done in a separate copy of the project (a Git worktree) on its own branch. Your files and your
  current branch stay as they are.
- Taskonimo receives the agent's messages, short descriptions of its steps, the result, this computer's name and the
  folder. It does not receive file contents or the output of commands.
- What the agent may do here is set only here, in `~/.taskonimo/config.json`.

It uses the Go standard library only.

## Commands

| Command | Does |
|---|---|
| `taskonimo-agent connect --server URL` | connects the project in the current folder |
| `taskonimo-agent status` | shows the connection, the projects and the current task |
| `taskonimo-agent run` | works in the foreground |
| `taskonimo-agent disconnect` | stops the service and forgets the connection |

macOS and Linux, on arm64 and amd64.

## Settings

`~/.taskonimo/config.json`:

- `permissionMode`: Claude Code's permission mode, `auto` by default. Nobody is there to answer a permission
  question, so whatever the mode would ask about is refused.
- `ownMcpServers`: `true` lets the agent use the MCP servers you set up in Claude Code. `false` by default, because the
  agent works unattended and reads text written by other people.
- `model`: the model to use; empty means your own default.

## Development

`mise run test`, `mise run build`. The messages exchanged with the server are in `internal/proto/testdata`, a copy of
`api/agent/examples` of the Taskonimo repository.

## License

[MIT](LICENSE)
