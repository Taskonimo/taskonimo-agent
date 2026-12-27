"""One person, a computer and one task after another, then a second computer for a chain. Run by e2e.sh; the standard library only."""
import http.cookiejar, json, os, pathlib, re, signal, subprocess, sys, time, urllib.error, urllib.request

WORK, BASE, EMAIL, PASSWORD = pathlib.Path(sys.argv[1]).resolve(), *sys.argv[2:5]
AGENT = WORK / "taskonimo-agent"
BIN, HOME, REPO = WORK / "bin", WORK / "home", WORK / "shop"

# What stands in for Claude Code. It answers the questions of `connect`, and does what the words in its
# prompt say. The conversations it "knows" are files, as with the real one.
CLAUDE = r'''#!/usr/bin/env python3
import json, os, pathlib, subprocess, sys, time
args = sys.argv[1:]
if args == ["--help"]:
    print("--json-schema --permission-prompts --strict-mcp-config --session-id\n --effort <level>  Level (low, high)"); sys.exit()
if args[:2] == ["auth", "status"]:
    print('{"loggedIn": true}'); sys.exit()
if "--no-session-persistence" in args:  # the question for its models
    if json.loads(sys.stdin.read())["request"] != {"subtype": "list_models"}:
        sys.exit("not the question for the models")
    newest = pathlib.Path(__file__).parent / "newest"
    name = newest.read_text() if newest.exists() else "5.5"
    print(json.dumps({"type": "control_response", "response": {"subtype": "success", "request_id": "taskonimo-models", "response": {"models": [
        {"value": "opus", "resolvedModel": "claude-opus-" + name.replace(".", "-"), "displayName": "Opus " + name, "supportedEffortLevels": ["low", "high"]}]}}}))
    sys.exit()
value = lambda name: args[args.index(name) + 1]
resume = "--resume" in args
talk = pathlib.Path(__file__).parent / ("talk-" + value("--resume" if resume else "--session-id"))
if resume and not talk.exists():
    print("No conversation found", file=sys.stderr); sys.exit(1)
prompt = sys.stdin.read()
with talk.open("a") as f:
    f.write(json.dumps({"prompt": prompt, "resume": resume, "cwd": os.getcwd(), "pid": os.getpid(), "args": args, "place": os.environ.get("TASKONIMO_PLACE")}) + "\n")
def say(**line): print(json.dumps(line), flush=True)
def tool(name, **given): say(type="assistant", message={"content": [{"type": "tool_use", "name": name, "input": given}]})
def end(**answer): say(type="result", subtype="success", is_error=False, result="", structured_output=answer); sys.exit()
say(type="system", subtype="init")
if "--model" in args and value("--model") == "no-such":
    say(type="result", subtype="success", is_error=True, result="There's an issue with the selected model (no-such). It may not exist or you may not have access to it."); sys.exit(1)
if "TRAVEL" in prompt or "From here." in prompt or "There it is." in prompt or "Back: " in prompt:  # each stage on a computer of its own
    note, seen = pathlib.Path("note.txt"), pathlib.Path("app.txt").read_text()
    if "Back: " in prompt:
        end(status="done", message="Good.")
    if "There it is." in prompt:
        end(status="done", message="Back: " + note.read_text() + seen)
    if "From here." in prompt:
        got = note.read_text() + seen
        note.write_text("two\n")
        end(status="send_back", message="There it is. " + got)
    pathlib.Path("app.txt").write_text("committed\n")
    subprocess.run(["git", "-c", "user.name=T", "-c", "user.email=t@example.com", "commit", "-qam", "travel"], check=True)
    note.write_text("one\n")  # never committed
    end(status="done", message="From here.")
if "your stage of the Taskonimo task" in prompt or "From the stage" in prompt or "You were waiting" in prompt:
    work = pathlib.Path("stage.txt")  # never committed: only one copy for all stages shows it to the next one
    if "Too short." in prompt:
        work.write_text(work.read_text() + "longer\n"); end(status="done", message="Longer.")
    if "Report of the first" in prompt or "Longer." in prompt:
        if work.read_text() != "first\nlonger\n":
            end(status="send_back", message="Too short.")
        end(status="later", message="CI is running", wake_in_minutes=1)
    if "You were waiting" in prompt:
        subprocess.run("git add stage.txt && git -c user.name=T -c user.email=t@example.com commit -qm stage", shell=True, check=True)
        end(status="done", message="CI is green.")
    work.write_text("first\n")
    end(status="done", message="Report of the first")
if "WAIT" in prompt:  # until the test lets it go
    while not (pathlib.Path(__file__).parent / ("go-" + value("--session-id"))).exists():
        time.sleep(0.05)
    end(status="done", message="Waited.")
if "SLOW" in prompt or "interrupted" in prompt:
    tool("Bash", command="make", description="Running a long build")
    if "interrupted" in prompt:
        end(status="done", message="Finished after the interruption.")
    subprocess.Popen(["sleep", "600"])  # a child that must not outlive the turn
    time.sleep(600)
if not resume:
    tool("Read", file_path=os.getcwd() + "/app.txt")
    end(status="needs_input", message="Which colour?", options=["Red", "Blue"])
pathlib.Path("app.txt").write_text(prompt)
tool("Edit", file_path=os.getcwd() + "/app.txt")
subprocess.run(["git", "-c", "user.name=T", "-c", "user.email=t@example.com", "commit", "-qam", "colour"], check=True)
end(status="done", message="The colour is " + prompt.strip(), pull_request_url="https://github.com/acme/shop/pull/7")
'''

# What stands in for Codex: another program with ids of its own for its conversations.
CODEX = r'''#!/usr/bin/env python3
import json, sys
args = sys.argv[1:]
if args == ["exec", "--help"]:
    print("--approve-for-me --output-schema --json"); sys.exit()
if args == ["login", "status"]:
    sys.exit()
if args == ["debug", "models"]:
    print('{"models": [{"slug": "gpt-e2e", "visibility": "list", "supported_reasoning_levels": [{"effort": "high"}]}]}'); sys.exit()
if args[:2] == ["mcp", "list"]:
    print("[]"); sys.exit()
prompt, resume = sys.stdin.read(), "resume" in args
if resume and args[-3:] != ["resume", "codex-talk-1", "-"]:
    print("no rollout found", file=sys.stderr); sys.exit(1)
def say(**line): print(json.dumps(line), flush=True)
say(type="thread.started", thread_id="codex-talk-1")
say(type="item.started", item={"type": "command_execution", "command": "cat secret"})
answer = {"status": "done", "message": "Codex took " + prompt} if resume else {"status": "needs_input", "message": "Which size?", "options": ["S", "L"]}
say(type="item.completed", item={"type": "agent_message", "text": json.dumps(answer)})
say(type="turn.completed")
'''


class Person:
    def __init__(self):
        class Local(http.cookiejar.DefaultCookiePolicy):
            def return_ok_secure(self, cookie, request):  # localhost is a secure context
                return True
        self.http = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar(Local())))
        self.csrf = ""
        self("GET", "/api/session")
        self("POST", "/api/session", {"email": EMAIL, "password": PASSWORD})

    def __call__(self, method, path, body=None):
        req = urllib.request.Request(BASE + path, method=method, data=None if body is None else json.dumps(body).encode())
        req.add_header("Origin", BASE)
        req.add_header("Content-Type", "application/json")
        req.add_header("X-CSRF-Token", self.csrf)
        try:
            with self.http.open(req) as r:
                raw = r.read()
        except urllib.error.HTTPError as e:
            raise SystemExit(f"{method} {path} -> {e.code} {e.read()[:300]!r}")
        out = json.loads(raw) if raw else None
        if isinstance(out, dict) and out.get("csrfToken"):
            self.csrf = out["csrfToken"]
        return out


def check(what, got, want=True):
    if got != want:
        raise SystemExit(f"FAILED: {what}: {got!r}, want {want!r}\n--- agent.log\n{(HOME / 'agent.log').read_text()}")
    print("ok  ", what)


def until(what, look, want, seconds=20):
    end = time.monotonic() + seconds
    while (got := look()) != want and time.monotonic() < end:
        time.sleep(0.1)
    check(what, got, want)


def git(*args, at=REPO):
    return subprocess.run(["git", *args], cwd=at, check=True, capture_output=True, text=True).stdout.strip()


def alive(pid):
    try:
        os.kill(pid, 0)
        return True
    except ProcessLookupError:
        return False


for d in (BIN, REPO):
    d.mkdir()
(BIN / "claude").write_text(CLAUDE)
(BIN / "codex").write_text(CODEX)
# No service manager: the helper of this test must not become a service of whoever runs it.
for name in ("systemctl", "launchctl", "loginctl", "xdg-open", "open"):
    (BIN / name).write_text("#!/bin/sh\nexit 1\n")
for f in BIN.iterdir():
    f.chmod(0o755)
ENV = {**os.environ, "PATH": f"{BIN}:{os.environ['PATH']}", "HOME": str(WORK), "TASKONIMO_HOME": str(HOME)}
git("init", "-qb", "main")
(REPO / "app.txt").write_text("grey\n")
git("add", ".")
git("-c", "user.name=T", "-c", "user.email=t@example.com", "commit", "-qm", "first")
(REPO / "app.txt").write_text("my unfinished change\n")  # what the person has open must stay
before = git("status", "--porcelain"), git("rev-parse", "HEAD"), git("branch", "--show-current")

me = Person()
org = me("POST", "/api/organizations", {"name": "Helper e2e"})["id"]
project = me("POST", f"/api/organizations/{org}/projects", {"name": "Shop", "abbreviation": "SHP"})["id"]


def join(folder, env):
    connect = subprocess.Popen([AGENT, "connect", "--server", BASE], cwd=folder, env=env, stdout=subprocess.PIPE, text=True)
    code = ""
    for line in connect.stdout:
        if found := re.search(r"Code: (\S+)", line):
            code = found[1]
            break
    me("POST", f"/api/me/computers/requests/{code}/approve", {"organizationId": org, "projectId": project})
    connect.communicate(timeout=30)


join(REPO, ENV)
check("the config is readable by its owner only", (HOME / "config.json").stat().st_mode & 0o777, 0o600)


def start(env=ENV):
    return subprocess.Popen([AGENT, "run"], env=env, start_new_session=True)


def give(title, agent="claude", role=None, chain=None):  # said each time: Taskonimo remembers the last one
    task = me("POST", f"/api/organizations/{org}/projects/{project}/tasks", {"title": title})
    path = f"/api/organizations/{org}/tasks/{task['id']}/agent"
    run = me("POST", path + "/runs", {"computerId": None, "chainId": chain} if chain else {"computerId": None, "roleId": role} if role else {"computerId": None, "agent": agent})["id"]
    return run, lambda: me("GET", path)["runs"][0]


def talk(run):
    file = BIN / f"talk-{run}"
    return [json.loads(line) for line in file.read_text().splitlines()] if file.exists() else []


def messages(run):
    return me("GET", f"/api/organizations/{org}/agent-runs/{run}/messages")["items"]


def computers():
    return me("GET", "/api/me/computers")["items"]


def act(run, what, body=None):
    return me("POST", f"/api/organizations/{org}/agent-runs/{run}/{what}", body)


helper, second = start(), None
try:
    run, now = give("Choose a colour")
    until("the agent asks", lambda: now()["state"], "waiting")
    question = messages(run)[-1]
    check("the question has its ready answers", question["options"], ["Red", "Blue"])
    check("the step names the file inside the project", [m["text"] for m in messages(run) if m["kind"] == "step"], ["app.txt"])
    act(run, "messages", {"clientId": "a1a1a1a1-0000-4000-8000-000000000001", "text": "Blue"})
    until("the answer leads to the result", lambda: now()["state"], "ready")
    turns = talk(run)
    check("the same conversation went on with the answer", [(t["resume"], t["prompt"]) for t in turns][1:], [(True, "Blue")])
    result = now()
    check("the result has its pull request", result["pullRequestUrl"], "https://github.com/acme/shop/pull/7")
    check("the work is on the run's own branch", git("show", f"{result['branch']}:app.txt"), "Blue")
    check("the person's own files and branch are as they were", (git("status", "--porcelain"), git("rev-parse", "HEAD"), git("branch", "--show-current")), before)
    copy = turns[0]["cwd"]
    act(run, "close")
    until("the copy is removed after Done", lambda: os.path.exists(copy), False)

    run, now = give("Choose a size", "codex")
    until("another agent asks", lambda: now()["state"], "waiting")
    check("it is the chosen one", (now()["agent"], messages(run)[-1]["text"]), ("codex", "Which size?"))
    act(run, "messages", {"clientId": "a1a1a1a1-0000-4000-8000-000000000002", "text": "L"})
    until("its own conversation goes on", lambda: now()["state"], "ready")
    check("with the answer", messages(run)[-1]["text"], "Codex took L")
    command = act(run, "terminal")["command"]
    check("the terminal opens that conversation", command.endswith("codex resume codex-talk-1"), True)
    act(run, "close")

    mine = next(c for c in computers() if any(l["projectId"] == project for l in c["links"]))
    link = next(l["id"] for l in mine["links"] if l["projectId"] == project)
    places = lambda role, n: me("PUT", f"/api/me/computers/{mine['id']}/links/{link}/places", {"roleId": role, "places": n})
    go = lambda run: (BIN / f"go-{run}").touch()
    places(None, 2)
    (a, now_a), (b, now_b), (c, now_c) = [give(f"WAIT {n}") for n in "abc"]
    until("two agents work at once", lambda: len(talk(a)) + len(talk(b)), 2)
    check("each with a number of its own", sorted(t["place"] for t in talk(a) + talk(b)), ["1", "2"])
    check("and a copy of its own", talk(a)[0]["cwd"] != talk(b)[0]["cwd"])
    check("the third waits", (now_c()["state"], talk(c)), ("queued", []))
    status = subprocess.run([AGENT, "status"], env=ENV, capture_output=True, text=True).stdout
    check("status names both", re.search(r"Working now: SHP-\d+, SHP-\d+\n", status) is not None)
    act(a, "stop")
    until("a stopped one makes room", lambda: len(talk(c)), 1)
    check("the other goes on", now_b()["state"], "working")

    new_role = lambda name, agent, model, effort, n: me("POST", "/api/me/agent-roles", {"name": name, "instructions": f"You are the {name}.", "agent": agent,
        "model": model, "effort": effort, "places": [{"linkId": link, "places": n}]})["id"]
    developer, reviewer = new_role("Developer", "claude", "opus", "high", 1), new_role("Reviewer", "codex", "gpt-e2e", None, 1)
    (d, now_d), (e, now_e) = [give(f"WAIT as {n}", role=developer) for n in "de"]
    r, now_r = give("Review", role=reviewer)
    until("a role with a free place passes one that waits", lambda: now_r()["state"], "waiting")
    until("the first Developer works", lambda: len(talk(d)), 1)
    check("the second one waits", (now_e()["state"], talk(e)), ("queued", []))
    args = talk(d)[0]["args"]
    check("the role's model and level reach the agent", (args[args.index("--model") + 1], args[args.index("--effort") + 1]), ("opus", "high"))
    check("with its instructions", "You are the Developer." in args[args.index("--append-system-prompt") + 1])
    for run in (b, c, d, e):
        go(run)
    for now in (now_b, now_c, now_d, now_e):
        until("all of them end", lambda: now()["state"], "ready")

    coder, checker = new_role("Coder", "claude", None, None, 1), new_role("Checker", "claude", None, None, 1)
    stage = lambda name, role, back=None: {"kind": "agent" if role else "person", "name": name, "instructions": f"Do {name}.", "roleId": role, "mayMerge": False, "backTo": back}
    chain = me("POST", "/api/me/agent-chains", {"name": "Shop way", "maxReturns": 3, "stages": [stage("Code", coder), stage("Check", checker, 1), stage("Merge", None, 1)]})["id"]
    first, now = give("Go through stages", chain=chain)
    until("a chain goes by itself up to the wait for CI", lambda: now()["wakeAt"] is not None, True, 40)
    runs = lambda: me("GET", f"/api/organizations/{org}/tasks/{now()['taskId']}/agent")["runs"]
    check("it stands at the second stage, sent back once", (now()["chain"]["position"], now()["chain"]["returns"], len(runs())), (2, 1, 3))
    places_of = {t["cwd"] for r in runs() for t in talk(r["id"])}
    check("all its stages worked in one copy", len(places_of), 1)
    check("the first stage went on in its conversation", [t["resume"] for t in talk(first)], [False, True])
    sleeper = now()["id"]
    f, now_f = give("WAIT beside", role=checker)
    until("a run that waits takes no place", lambda: len(talk(f)), 1)
    go(f)
    until("the other one ends", lambda: now_f()["state"], "ready")
    until("it goes on by itself when its time has come", lambda: now()["state"], "ready", 100)
    check("in the same conversation, at the person's stage", (now()["id"], [t["resume"] for t in talk(sleeper)], now()["chain"]["position"]), (sleeper, [False, True], 3))
    copy = places_of.pop()
    check("the copy is still there", os.path.exists(copy))
    act(sleeper, "close")
    until("and goes with the whole chain", lambda: os.path.exists(copy), False)

    # Another computer of the same person, with a clone of the project; the remote is all they share.
    remote, clone, other = WORK / "remote.git", WORK / "other-shop", {**ENV, "TASKONIMO_HOME": str(WORK / "other-home")}
    git("init", "-q", "--bare", "-b", "main", str(remote))
    git("remote", "add", "origin", str(remote))
    git("push", "-q", "origin", "main")
    git("clone", "-q", str(remote), str(clone))
    known = {c["id"] for c in computers()}
    join(clone, other)
    second = start(other)
    their = next(c for c in computers() if c["id"] not in known)
    helper.terminate()  # it would tell of the new remote within two minutes
    helper.wait(timeout=15)
    helper = start()
    can = lambda: {c["id"]: c["carries"] for c in me("GET", f"/api/organizations/{org}/tasks/{now()['taskId']}/agent")["give"]["computers"]}
    until("both computers can hand code over", can, {mine["id"]: True, their["id"]: True})
    there = me("POST", "/api/me/agent-roles", {"name": "Elsewhere", "instructions": "", "agent": "claude", "model": None, "effort": None,
        "places": [{"linkId": their["links"][0]["id"], "places": 1}]})["id"]
    trip = me("POST", "/api/me/agent-chains", {"name": "Two computers", "maxReturns": 3, "stages": [stage("Write", coder), stage("Look", there, 1), stage("Merge", None, 1)]})["id"]
    first, now = give("TRAVEL", chain=trip)
    until("a chain goes to another computer and back", lambda: (now()["chain"]["position"], now()["chain"]["returns"], now()["state"]) if now()["state"] != "ready" else "ready", "ready", 60)
    told = {m["text"] for r in runs() for m in messages(r["id"])}
    check("the other computer got both the commit and what was not committed", "There it is. one\ncommitted" in told or sorted(told))
    check("and the first one what was changed there", "Back: two\ncommitted" in told or sorted(told))
    cwds = {t["cwd"] for r in runs() for t in talk(r["id"])}
    check("each computer has one copy", (len([c for c in cwds if c.startswith(str(HOME))]), len(cwds)), (1, 2))
    branch, refs = now()["branch"], lambda: git("ls-remote", str(remote)).splitlines()
    check("the branch is the same in both clones", git("rev-parse", branch), git("rev-parse", branch, at=clone))
    check("no branch was published", [r.split("\t")[1] for r in refs() if "/heads/" in r], ["refs/heads/main"])
    check("the code went through a ref of its own", len([r for r in refs() if "refs/taskonimo/chains/" in r]), 1)
    act(now()["id"], "close")
    until("both copies go with the chain", lambda: [c for c in cwds if os.path.exists(c)], [])
    until("and the ref in the remote", lambda: [r for r in refs() if "taskonimo" in r], [])
    check("the person's files are as they were", (git("status", "--porcelain"), git("rev-parse", "HEAD"), git("branch", "--show-current")), before)
    me("DELETE", f"/api/me/computers/{their['id']}")
    check("the second computer is disconnected", second.wait(timeout=15), 0)

    for model, effort, why in (("no-such", None, "model_unavailable"), (None, "huge", "effort_unavailable")):
        run, now = give("Impossible", role=new_role(why, "claude", model, effort, 1))
        until(why, lambda: now()["state"], "failed")
        check("it is named", (now()["private"]["failure"], now()["private"]["failureDetail"]), (why, model or effort))
    models = me("GET", "/api/me/agent-roles")["models"]
    listed = lambda all: sorted((m["agent"], m["id"], m["name"], m["newest"], m["efforts"]) for m in all)
    check("the page knows the models", listed(models), [
        ("claude", "claude-opus-5-5", "Opus 5.5", False, ["low", "high"]), ("claude", "opus", "Opus 5.5", True, ["low", "high"]), ("codex", "gpt-e2e", None, False, ["high"])])
    (BIN / "newest").write_text("5.6")
    me("POST", "/api/me/agent-models/refresh")
    until("asked again, the agents tell the new ones", lambda: [m["id"] for m in me("GET", "/api/me/agent-roles")["models"] if m["agent"] == "claude"], ["opus", "claude-opus-5-6"])
    until("and nobody waits any more", lambda: {c["modelLists"] for c in me("GET", "/api/me/computers")["items"]}, {"ready"})

    in_repo = lambda *args: subprocess.run([AGENT, *args], cwd=REPO, env=ENV, check=True, capture_output=True, text=True).stdout
    agents = lambda: next(l for c in computers() for l in c["links"] if l["id"] == link)["agents"]
    in_repo("disable", "codex", "--project")
    helper.terminate()  # it would notice within two minutes
    helper.wait(timeout=15)
    helper = start()
    until("an agent is switched off for this project", agents, ["claude"])
    check("status says so", "only here: Codex off" in in_repo("status"))
    check("and changes nothing", agents(), ["claude"])
    in_repo("enable", "codex", "--project")
    places(None, 1)

    run, now = give("SLOW build")
    until("a long turn works", lambda: len(talk(run)), 1)
    until("its step is seen", lambda: len(messages(run)), 1)
    pid = talk(run)[0]["pid"]
    group = lambda: subprocess.run(["pgrep", "-g", str(pid)], capture_output=True).returncode == 0
    act(run, "stop")
    until("Stop ends the agent with its children", group, False, 10)
    check("the run is stopped", now()["state"], "stopped")

    run, now = give("SLOW again")
    until("another long turn works", lambda: len(talk(run)), 1)
    pid = talk(run)[0]["pid"]
    os.kill(helper.pid, signal.SIGKILL)
    helper.wait()
    check("the agent outlives a killed helper", alive(pid))
    helper = start()
    until("the next helper goes on with the turn", lambda: now()["state"], "ready")
    check("nobody works twice", group(), False)
    check("the turn went on in the same conversation", [t["resume"] for t in talk(run)], [False, True])
    check("one result is stored", len([m for m in messages(run) if m["kind"] == "result"]), 1)

    run, now = give("SLOW until disconnected")
    until("a turn works before the disconnection", lambda: len(talk(run)), 1)
    pid = talk(run)[0]["pid"]
    me("DELETE", f"/api/me/computers/{mine['id']}")
    until("a disconnected helper ends its agent", group, False, 10)
    check("and itself", helper.wait(timeout=10), 0)
    check("the run says why", (now()["state"], now()["private"]["failure"]), ("stopped", "computer_disconnected"))
    check("the access is forgotten here", json.loads((HOME / "config.json").read_text()).get("token", ""), "")
    log = (HOME / "agent.log").read_text()
    check("the log has no conversation", [w for w in ("Which colour", "Blue", "SLOW", "Which size", "secret") if w in log], [])
finally:
    for one in (helper, second):
        if one and one.poll() is None:
            one.terminate()
            one.wait(timeout=15)
print("all is well")
