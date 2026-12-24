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

## Connecting a computer

Run this in the folder of your project, a Git repository, with Claude Code installed and signed in (the page "AI agents" in Taskonimo shows it for your server):

```sh
curl -fsSL https://app.taskonimo.com/agent | sh
```

The terminal shows a link and a short code. Open the link in the browser where you are signed in to Taskonimo, compare
the code, choose the project and approve the connection. The program then gets an access key of its own, for this computer only; you can
revoke it on the page "AI agents" at any time.

**The program never asks for your Taskonimo password.** Do not type it into a terminal, whatever asks for it.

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

- `permissionMode`: Claude Code's permission mode, `auto` by default. See [Questions and permissions](#questions-and-permissions).
- `ownMcpServers`: `true` lets the agent use the MCP servers you set up in Claude Code. `false` by default, because the
  agent works unattended and reads text written by other people.
- `model`: the model to use; empty means your own default.

## Questions and permissions

These are two different things:

- **Questions about the task** always reach you. The agent stops, its question appears in the task in Taskonimo, and it
  goes on from the same place after your answer. No setting here changes that.
- **Permission prompts of Claude Code** ("may I run this command?") have nobody to answer them, because the agent works
  unattended. The permission mode decides what is allowed, and whatever it would ask about is refused. A refusal does
  not end the task: the agent looks for another way, and is told to say in the task what was refused when it cannot do
  without it.

A reply in the task may not be enough to allow a refused action. To allow it, either add a permission for it to your
Claude Code settings, or choose "Open in terminal" in the task, confirm the action there and press "Continue" in
Taskonimo.

## Development

`mise run test`, `mise run build`. The messages exchanged with the server are in `internal/proto/testdata`, a copy of
`api/agent/examples` of the Taskonimo repository.

`scripts/e2e.sh` tests the program against a local Taskonimo server. It takes the password of a throwaway test account,
because it signs in and approves the connection in place of a person. It is not needed to use the program and is not
part of the releases; never give it the password of a real account.

## License

[MIT](LICENSE)
