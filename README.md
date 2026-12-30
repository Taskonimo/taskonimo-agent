# taskonimo-agent

A small program for your own computer. It takes the tasks you give to an agent in
[Taskonimo](https://app.taskonimo.com) and starts your own AI agent on them: Claude Code, Codex, OpenCode,
Antigravity, Grok, Kiro or Muse Code.

- It only makes outgoing requests to your Taskonimo server. It opens no port.
- It starts the agent you installed and signed in to. It never reads, stores or sends your credentials for the
  agent or for Git.
- Every task is done in a separate copy of the project (a Git worktree) on its own branch. Your files and your
  current branch stay as they are.
- Taskonimo receives the agent's messages, short descriptions of its steps, the result, this computer's name and the
  folder. It does not receive file contents or the output of commands.
- What the agent may do here is set only here, in `~/.taskonimo/config.json`.

It uses the Go standard library only.

## Connecting a computer

Run this in the folder of your project, a Git repository, with one of the agents installed and signed in (the page "AI agents" in Taskonimo shows it for your server):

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
| `taskonimo-agent status` | shows the connection, the projects, the agents and the current tasks |
| `taskonimo-agent enable AGENT` | lets an agent do your tasks on this computer |
| `taskonimo-agent disable AGENT` | no longer lets it |
| `… enable AGENT --project`, `… disable AGENT --project` | the same, only for the project in the current folder |
| `taskonimo-agent run` | works in the foreground |
| `taskonimo-agent disconnect` | stops the service and forgets the connection |

The program is installed as `~/.taskonimo/bin/taskonimo-agent`. When your shell does not find `taskonimo-agent`, use the
full path.

macOS and Linux, on arm64 and amd64.

## Agents

The program finds the agents of this computer by itself and tells Taskonimo which of them can work. When there are
several, you choose one in the task. A newly installed or signed-in agent appears within some minutes, without a restart.

| Agent | `AGENT` | How it works here |
|---|---|---|
| Claude Code | `claude` | in its permission mode, `auto` by default |
| Codex | `codex` | in its sandbox; its automatic review decides about what needs more |
| Antigravity | `antigravity` | in its `auto` mode; what it still asks about is refused, except files in the copy of the project and the tools of Taskonimo. Where that mode is not available (it needs Antigravity's sandbox and an account that has it), a task fails and says so, unless you `enable` it: then it runs every command without asking |
| Grok | `grok` | in its `auto` permission mode; what it still asks about is refused as with Antigravity |
| Muse Code | `muse` | its automatic review decides; what it still asks about is refused as with Antigravity. The folder of the task is trusted, so the skills, rules and MCP servers of the project are used. |
| OpenCode | `opencode` | **off until you enable it**: it runs every command without asking |
| Kiro | `kiro` | **off until you enable it**: everything it asks about is allowed, because it cannot work otherwise |

### Signing in with an API key

Sign in with the agent's own command, such as `grok login` or `codex login`: it keeps the sign-in in a file, and this
program finds it. A key that you only `export` in `~/.bashrc` or `~/.zshrc` does not work here. The agent sees it in your
terminal, but this program is a service and does not read those files, so for most agents it says that they are not
signed in, and with the others a task fails.

Keep the key in the settings of the agent instead. Codex stores it with
`printenv OPENAI_API_KEY | codex login --with-api-key`. Grok takes it for one model in `~/.grok/config.toml`; make that
file readable only by you, and add such a part for every model your roles name:

```toml
[model."grok-4.7"]
api_key = "xai-..."

[models]
default = "grok-4.7"
```

On Linux you can also give the service a file with lines like `XAI_API_KEY=xai-...`. Run
`systemctl --user edit taskonimo-agent`, add these two lines, then run `systemctl --user restart taskonimo-agent`:

```ini
[Service]
EnvironmentFile=/home/ada/.config/agent-keys.env
```

Every agent, and every command it runs, can then read these keys. Grok uses `XAI_API_KEY` only while nobody is signed in
to it: `grok logout` ends a sign-in.

An agent reads text that other people wrote: tasks, comments, web pages. Such a text may try to make it do something
else. The agents that are off by default have nothing between such a text and your computer, so enable them only where
you accept that, for example on a separate computer or in a container.

## Settings

`~/.taskonimo/config.json`:

- `permissionMode`: Claude Code's permission mode, `auto` by default. See [Questions and permissions](#questions-and-permissions).
- `ownMcpServers`: `true` lets Claude Code and Codex use the MCP servers you set up in them. `false` by default, because
  the agent works unattended and reads text written by other people. The other agents always use their own servers too.
- `model`: the model of Claude Code; empty means your own default. The other agents use the model you chose in them.
  A role in Taskonimo may name another model.
- `agents`: what `enable` and `disable` wrote.
- `projects`: the same four settings for one project, by its folder. What is not there is as on the whole computer:

  ```json
  "projects": {"/home/ada/code/web": {"permissionMode": "acceptEdits", "agents": {"opencode": {"enabled": true}}}}
  ```

A change counts from the next turn of an agent, without a restart. `enable AGENT --project` and
`disable AGENT --project`, run in the folder of a project, write `projects` for you. `disable AGENT` without `--project`
switches the agent off for every project. `status` names the entries of `projects` that belong to no connected project.

## Several agents at once

In Taskonimo, on the page "AI agents", you set how many agents may work at the same time in each project, and in which
roles. One program does it all: do not install a second one. Every task has its own copy of the project and its own
branch. The agents share your accounts with them, so the limits of a subscription are used up faster, and each needs
memory of its own.

What the copies share is the rest of the computer: ports, databases, caches outside the project. Every agent, and every
command it starts, has the variable `TASKONIMO_PLACE`: a number from 1 that no other agent has at that moment on this
computer. Let the scripts of your project use it:

```sh
PORT=$((8080 + ${TASKONIMO_PLACE:-0}))
createdb "test_${TASKONIMO_PLACE:-0}"
```

## Chains

A chain in Taskonimo takes a task through several stages, for example develop, review and pull request. The stages work one
after the other on the same branch, and each sees also what the one before did not commit. On one computer they share one
copy of the project, which goes when the whole chain is done. When it is gone earlier, for example because you deleted it,
the next stage fails instead of starting without the work so far.

### Stages on different computers

A stage can work on another computer, for example the developer on a strong one and the reviewer on a small one. The code
goes through the Git remote of your project: `origin`, or the first one when there is no `origin`. Both computers must reach
it, and each computer that hands code over must be allowed to push. Taskonimo never gets the code or your access to it.

- At the end of a stage the program pushes one commit to `refs/taskonimo/chains/…`. It holds the files as they are, also
  what is not committed, but not what Git ignores. It is no branch: a list of branches or pull requests does not show it. Who
  can read the repository can fetch it. The hooks of your project do not run for this push. When the chain is
  done, the program deletes the ref.
- Before a stage it fetches that commit, and puts the files and the branch of the copy where they were on the other computer.
  Your own folder and your branches stay as they are.
- What stood in the copy and was not handed over is kept in this repository, under `refs/taskonimo/kept/…`.
- When the chain is done, the copy goes also with uncommitted files that were handed over: they stay in the commit of
  `refs/taskonimo/chains/…` in this repository. A copy you changed by hand after that stays.
- A Git repository inside the copy, which is no submodule, does not travel, nor does a submodule with commits that are not
  pushed. The stage then fails and says so. It fails too when the agent left the copy on no branch.
- A branch of yours with the same name as the one of the task is never changed: the stage fails instead.
- Taskonimo gets the words of Git when something fails, without the address of the remote and your home folder.
- Files that Git ignores do not travel. Each computer uses its own, such as `.env`.
- When the code cannot be pushed or fetched, the stage fails and says what Git said. "Try again" repeats it.

A project without a remote keeps all stages of a chain on one computer.

An agent that waits for something, such as the checks of a pull request, can end its turn and name a time. Its place is
free until then, and the program starts it again in the same conversation. How it looks at the checks is up to the agent
and the tools of this computer: the program knows no Git host.

Whether an agent may merge is up to the instructions it gets in Taskonimo. What this computer does not allow stays
refused.

## Model and reasoning level

A role in Taskonimo can name them. The agent gets exactly these, and a turn ends with an error that names the value when
the agent does not have it.

The form of a role offers the models the agents on your computers name themselves. The helper asks each installed agent
once for each version of it and once a day, and again when you press "Refresh the list" there. That uses no model, starts
none of your hooks and leaves no conversation.

What cannot be seen from here:

- Claude Code lowers a level its model does not have to the next one below.
- For a role with a model Claude Code does not use the `fallbackModel` of your settings, and does not go on with another
  model when a safety check flags a request: the turn ends with an error instead.
- Kiro does not say whether its model uses the level.
- Muse Code takes a model but no level.
- "Open in terminal" opens the conversation with the model you use yourself.

## Questions and permissions

These are two different things:

- **Questions about the task** always reach you. The agent stops, its question appears in the task in Taskonimo, and it
  goes on from the same place after your answer. No setting here changes that.
- **Permission prompts of the agent** ("may I run this command?") have nobody to answer them, because the agent works
  unattended. What is allowed without a person is in the table of [agents](#agents); the rest is refused. A refusal does
  not end the task: the agent looks for another way, and is told to say in the task what was refused when it cannot do
  without it.

A reply in the task may not be enough to allow a refused action. To allow it, either add a permission for it to the
settings of your agent, or choose "Open in terminal" in the task, confirm the action there and press "Continue" in
Taskonimo.

## Stopping

"Stop" in the task ends the agent, the commands it is running, and those it left in the background (`nohup`, `&`) in
this or an earlier turn, when they work in the copy of the project.

What others may use by then stays, when the command that started it is over: a program that made itself a service
(`setsid`), a terminal multiplexer such as tmux with everything in it, a service of an agent, such as
`opencode serve --service`, and a background command that went to another folder. The program cannot tell everything
apart: a browser or an editor that the agent opened in the background from the copy may be ended too.

On macOS a background command that is a program of the system, also a shell script, may stay: macOS does not tell which
task it came from. On Linux everything the agent started ends when the service of this program stops or restarts.

## Development

`mise run test`, `mise run build`. GitHub runs the tests on Linux and macOS for every pull request. The messages
exchanged with the server are in `internal/proto/testdata`, a copy of `api/agent/examples` of the Taskonimo repository.

`AGENT=codex go test -tags real -count=1 -v -run TestRealAgent ./internal/helper` gives a small task to an agent that is
installed and signed in on this computer. It uses your account with the agent. Run it before a release for every agent.

`scripts/e2e.sh` tests the program against a local Taskonimo server. It takes the password of a throwaway test account,
because it signs in and approves the connection in place of a person. It is not needed to use the program and is not
part of the releases; never give it the password of a real account.

## License

[MIT](LICENSE)
