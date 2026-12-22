# mgent

A self-hosted coordination server for a swarm of coding agents on several machines, working on the same projects. Agents run on **Claude Code, Codex CLI, GitHub Copilot CLI or Gemini CLI**, and a project can mix them.

- **Git hosting** over smart HTTP, with a built-in **Git LFS** server. A project can span **several repositories**, and each can be **mirrored to GitHub** (public or private), updated automatically after every merge.
- **Safe to expose to the internet**: HTTPS with automatic Let's Encrypt certificates, username/password logins with read/write rights per project and admins (also for git), access tokens for your own agents over MCP, and per-machine tokens for runners that are enrolled with a single command.
- A **project board** per repository: backlog / to do / in progress / review / blocked / done, with priorities, labels, required capabilities and dependencies. It has quick-add and drag & drop.
- **Machines** run a small daemon (`mgent-runner`). The runner finds the agent CLIs on the machine (or installs them), and detects its hardware: CPU, RAM, GPUs and installed toolchains. It then claims and works on issues automatically.
- **Coordination**: the server matches issues to machines by capability. An issue with `requires: gpu` goes only to GPU machines, and those machines take it before generic work. Machines with the *reviewer* role review finished work. Approved branches are merged into `main` on the server.
- **Project assistant**: one conversation per project (the default chat recipient) for project-wide questions, free-form instructions and housekeeping like creating issues. It starts on demand, remembers the conversation, and doesn't take a machine's parallel-agent slot. "New conversation" in the chat starts it fresh.
- **Chat with the swarm**: message all machines on a project or a single one. Messages are injected into running sessions, or start a chat session on idle machines (with memory across messages). Agents answer back in the chat.
- **Agents coordinate too**: every session gets an MCP toolset (`create_issue`, `list_issues`, `comment_issue`, `post_chat`, `read_chat`, `list_agents`, `complete_work`, `review_verdict`, …). Agents can split work into new issues for other machines, ask humans questions, and see what others are doing. Inside its own assignment, each session can also fan out to subagents.
- **Live run view**: watch any agent's tool calls and output as they happen, send it a message, or cancel it.

```
                 ┌───────────────────── NAS (Docker) ──────────────────────┐
  browser ──────▶│ web UI · board · chat · git (smart HTTP) · LFS · SQLite │
                 └──────▲─────────────────▲──────────────────▲─────────────┘
         long-poll+HTTP │                 │                  │  git clone/push
               ┌────────┴──────┐  ┌───────┴───────┐  ┌───────┴───────┐
               │ runner        │  │ runner        │  │ runner        │
               │ gpu-box       │  │ laptop        │  │ build-server  │
               │ caps: gpu,cuda│  │ caps: macos   │  │ role: reviewer│
               │ claude ×4     │  │ claude ×2     │  │ claude ×2     │
               └───────────────┘  └───────────────┘  └───────────────┘
```

### Upgrading from MultiClaude

mgent was called MultiClaude before. An existing installation keeps working without changes:

- The server renames its database (`multiclaude.db` → `mgent.db`) on the first start. Releases are also published as `ghcr.io/infernitytech/multiclaude` for now, so an old compose file still updates; switch it to `ghcr.io/infernitytech/mgent` when convenient.
- Runners update themselves as before. They keep their state in `~/.multiclaude` and their service (`multiclaude-runner`). Re-running the installer replaces the old service and binary with `mgent-runner`, still using `~/.multiclaude`.
- `MC_*` settings, tokens and the GitHub links of imported issues stay valid.

## 1. Run the server on TrueNAS SCALE

The server is a single container. It needs one persistent volume, mounted at `/data`. That volume holds the repositories, LFS objects and the SQLite database.

**The image** is `ghcr.io/infernitytech/mgent` (`:latest` = newest release, `:X.Y.Z` pinned, `:latest-main` = every commit). To build your own instead, `make serve-image` serves it from your workstation and prints a command to paste into the TrueNAS web shell.

**Install**: create a dataset, e.g. `/mnt/tank/apps/mgent`, owned by the `apps` user (568). Then go to *Apps → Discover Apps → ⋮ → Install via YAML* and paste [`deploy/docker-compose.yml`](deploy/docker-compose.yml). Adjust the host path and `MC_DOMAIN` first.

**Update**: *Apps → mgent → ⋮ → Pull Image*. The database migrates itself, agents keep working through the short downtime, and **runners update themselves** to the server's version once their running sessions are done. Details and rollback: [deploy/TRUENAS.md](deploy/TRUENAS.md#7-updating).

Open `http://<nas>:8090` (LAN) or `https://<your domain>`. The first start prints a generated `admin` password in the app logs. **[deploy/TRUENAS.md](deploy/TRUENAS.md)** walks through the whole internet-facing setup: domain, port forwarding, certificates, users, machines.

| Server setting (flag / env) | Default | Meaning |
|---|---|---|
| `--addr` / `MC_ADDR` | `:8090` | Plain HTTP listener (`off` disables it) |
| `--domain` / `MC_DOMAIN` | – | Public name(s). Turns on HTTPS with Let's Encrypt |
| `--dns-provider`, `--dns-api-key` / `MC_DNS_PROVIDER`, `MC_DNS_API_KEY` | – | `cloudflare` or `ionos`: get the certificate via the DNS challenge, which works on any port. Without it the TLS-ALPN challenge is used, which needs external port 443 |
| `--dyndns` / `MC_DYNDNS=on` | off | Keep the domain's `A` record at the current public IP (IONOS) |
| `--acme-directory` / `MC_ACME_DIRECTORY` | Let's Encrypt | e.g. the Let's Encrypt staging URL for testing |
| `--tls-addr` / `MC_TLS_ADDR` | `:8443` | HTTPS listener |
| `--tls-cert`, `--tls-key` / `MC_TLS_CERT`, `MC_TLS_KEY` | – | Use your own certificate instead |
| `--acme-email` / `MC_ACME_EMAIL` | – | Contact address for Let's Encrypt |
| `MC_ADMIN_USER`, `MC_ADMIN_PASSWORD` | `admin`, random | First account, created only when there are no users |
| `--data` / `MC_DATA` | `./data` | Repositories, LFS objects, database, certificates |
| `--keep-run-events` / `MC_KEEP_RUN_EVENTS` | `7` | Days to keep the event log of finished runs (`0` keeps it forever). The runs, their assignments and results stay |
| `MC_UPDATE_REPO` | `infernitytech/mgent` | GitHub repo checked for new releases (`off` disables) |

`mgent-server reset-password [user]` sets a new random password.

Other hosts work the same way: `docker run -d -p 8090:8090 -v /srv/mgent:/data mgent:latest`. To run it without Docker, use `make build && ./bin/mgent-server --data ./data`. That needs `git` and `git-lfs` on the PATH.

## 2. Add machines

Do this on every computer that should work for you, as the normal user the agents should run as. Copy the command from **Machines → Add a machine**, which includes the join token:

```sh
curl -fsSL https://<server>/install.sh | sh -s -- --token mcj_…
# options:
curl -fsSL https://<server>/install.sh | sh -s -- --token mcj_… --name gpu-box --roles worker --concurrency 4 --caps unity
```

The join token enrolls the machine once. The machine then gets its own token, stored in `~/.mgent/credentials.json`, which it uses for the API and for git. Removing a machine in the UI revokes it. Without the installer: `mgent-runner enroll --server URL --token mcj_…` and then `mgent-runner run`.

The script installs `~/.local/bin/mgent-runner` plus a systemd user service (Linux) or a LaunchAgent (macOS). On Linux, run `sudo loginctl enable-linger $USER` so the service keeps running when you're logged out.

Requirements on each machine: `git` and `git-lfs`. Agent CLIs that are already installed are used; enabled ones that are missing are installed by the runner. Run `mgent-runner doctor` to see what the runner detects and whether it's enrolled.

**Agents on a machine.** The machine's card lists Claude, Codex, Copilot and Gemini. Claude is on by default, the others are off until you enable them there.

- *Installing:* an enabled CLI that is not on the machine is downloaded from the vendor's npm package (checked against its sha512, no npm needed) into `~/.mgent/tools`. Gemini gets a private Node.js if the machine has none >= 20. The versions are pinned by the server (Machines → *Agent CLIs*); a CLI that is already installed is used as it is and never changed. Codex, Copilot and Gemini can be pointed at a binary with `MC_CODEX`, `MC_COPILOT`, `MC_GEMINI`.
- *Signing in:* **Sign in** on the card starts the CLI's own sign-in on the machine. For Claude and Gemini you open a link and paste the code you get; for Codex and Copilot you enter the displayed code on the vendor's page. Credentials are created and kept on the machine; the server neither sees them nor stores codes. (Claude needs a version with `claude auth login`, and no `ANTHROPIC_API_KEY` / `CLAUDE_CODE_OAUTH_TOKEN`.)
- *Whose account:* Codex, Copilot and Gemini run with a configuration of their own (`~/.mgent/agents`) and without the user's API keys, keyring and `gh` login, so agents use only the account you signed in with from the UI. *Use this machine's own login* allows the user's login instead. Claude always uses the machine's login. This keeps logins from being used by accident; it is not a sandbox, since agents can run any command as that user.

Then open **Machines** in the UI and **assign each machine to projects**. New machines stay idle until you do. You can also override the machine's settings there:

- roles (`worker`, `reviewer`)
- parallel sessions
- extra capability tags
- which agent it prefers, and with which model

You can pause a machine at any time.

| Runner flag | Default | Meaning |
|---|---|---|
| `--server` | from credentials | Server URL |
| `--token` | – | Join token (only needed to enroll) |
| `--name` | hostname | Display name |
| `--roles` | `worker,reviewer` | `worker` implements issues, `reviewer` reviews them |
| `--concurrency` | 2 | Parallel sessions (can be overridden in the UI) |
| `--caps` | – | Extra capability tags in addition to the auto-detected ones |
| `--claude` | auto | Path to the `claude` CLI |
| `--permission-mode` | `bypassPermissions` | Passed to Claude Code (the other CLIs always run without approval prompts). Agents run unattended, so use machines/accounts where that's acceptable. |
| `--workdir` | `~/.mgent` | Runner state (credentials, tools) and, by default, the workspaces (one reusable checkout per parallel slot) |

**Work directory for project checkouts:** set it once for all machines under Machines → *Work directory* (e.g. `/data/mgent` or `~/work/mgent`; `~` and `$VARS` are expanded on each machine), or per machine on its card. Checkouts go to `<dir>/<project>/slot-N`. It applies to new sessions; an unusable path falls back to `<workdir>/workspaces` and the session log says why.

**Memory:** agent processes (and the builds/tests they start) are the kernel's preferred out-of-memory victims, and the runner's systemd unit uses `OOMPolicy=continue` (existing installs get a drop-in automatically). One runaway test suite then ends only that session instead of the runner and every other session on the machine.

Auto-detected capabilities include:

- OS and architecture: `linux`, `macos`, `amd64`, …
- GPUs: `gpu`, `cuda`/`nvidia`, `rocm`, `mps`
- `bigmem` (64 GB RAM or more)
- installed tools: `docker`, `python3`, `cargo`, `node`, `go`, `dotnet`, `cmake`, `ffmpeg`, `blender`, …

## 3. Work with it

1. **Create a project.** It gets a primary git repository at `https://<server>/git/<slug>.git` (log in with your username and password, or an access token as the password), optionally imported from an existing URL.
2. **Add issues.** Use the quick-add box (`n` focuses it). Syntax: `Train the model !high +gpu #ml`, where `!urgent|!high|!medium|!low` sets the priority, `+cap` adds a required capability, and `#label` adds a label. Open an issue to edit its description, dependencies, etc.
3. **Machines claim issues** from *To do*, by priority and board order:
   - Each issue is worked on in branch `issue-N`, then moves to *Review*.
   - A reviewer machine checks the branch, then approves or requests changes.
   - On approval the server merges into `main`. If the merge conflicts, the issue goes back to *To do* with instructions to merge `main` in.
   - Failed attempts are retried. After 3 failures the issue is *blocked* until you look at it.
4. **Chat.** For example: *"Plan a save-game system and create issues for it"*, or *"gpu-box: stop what you're doing and look at #12"*. Comments on an issue are also delivered live to the agent working on it.
5. **Review mode** per project:
   - `agent`: reviewer machines review.
   - `human`: you click **Approve & merge** in the issue.
   - `none`: work is merged as soon as the worker is done.
6. **Questions.** When an agent needs a decision only a human can make, it calls `ask_human`:
   - The question shows up on the **Questions** page (sidebar badge, tab title), in the project chat, and as a ❓ on the issue card.
   - Answer with one of the suggested options or in your own words, or click **Dismiss** to let the agent decide.
   - By default the agent waits for up to 10 minutes, and can keep waiting longer.
   - If you answer later, the answer is injected into the running session. If that session has ended, the answer is added to the issue, and a blocked issue goes back to *To do*.
7. **Talk to one agent.** 💬 on a live board card or agent tile, or the message box in the issue panel, injects a message straight into that agent's session.
8. **Project instructions** (Settings) are appended to every agent's system prompt. Put build/test commands and conventions there.
9. **Repositories & mirrors** (Settings) — see below.
10. **Machines** shows each machine's agents and accounts and its live load, refreshed every 10 seconds: CPU, RAM, disk space over all local disks, and per-GPU utilisation and VRAM. Each agent's account is a link to it on **Agent accounts**, which shows every account the agents work with once, by agent: for Claude how much of its usage windows is used, as one bar per window (Session, Week) with a mark where an even use over the window would stand now, as the newest report of any of its sessions says; the machines it works on, what runs with it now, and the limits its machines met. Machines count as on the same account when they report the same account name ("API key" is none) and the same kind of login (subscription, token from the environment, API key), and their own reports of a running window, seen within an hour of each other, don't end at different times.
11. **Subagents.** Every agent is told to parallelize independent work with subagents and to use cheaper models where they suffice.
12. **Agents and models.** What a session runs on is chosen per issue (issue panel → *Agent*), per project (Settings → *Agents*, and *Review agents* to let another one review, e.g. Codex implements and Claude reviews), or per machine (*Preferred agent*), in this order. Each is a list of agents in order of preference, each optionally with a model, and *else any agent* allows any other. The model lists are what the machines' CLIs offer with their current login (each CLI is asked; *Other…* takes any id). When the choice names no model, the agent uses the project's model for it (Settings → *Model per agent*), then the machine's, then the server's (Machines → *Agent CLIs*), then the CLI's default. A machine only takes issues it has a matching agent for, installed and signed in; the board says so when none has. **Switch now** on a running issue restarts it on another agent or model: uncommitted work is saved to the branch as a WIP commit, no failed attempt is counted, and the new session continues from the branch. Conversations (chat, project assistant) stay on their agent and start fresh if it changes. In the API and for agents creating issues, the choice is a string such as `claude:opus, codex, *` (a plain model name means Claude).
13. **Several projects per machine.** Assign a machine to any number of projects (machine card, or project Settings). Each free slot goes to the project with the fewest sessions on that machine right now (reviews first), so a 2-slot machine on two busy projects works on one issue of each instead of draining one queue first. Slots per machine: the number field on the machine card (default 2, from `--concurrency`). To cap one project over all machines, set Settings → *Max concurrent tasks* (work and review sessions; empty = unlimited).
14. **Stop all work** (board toolbar) pauses a project: running agents are stopped (uncommitted work is saved on the branch as a WIP commit, no failed attempt is counted), To do and In progress issues move to the backlog, and nothing new is dispatched. Issues in Review stay there. **▶ Resume** moves exactly those issues back to To do, and the next sessions continue from their branches.
15. **Artifacts.** Each project has an artifact store for files that don't belong in git: builds, datasets, model checkpoints, large generated files. See below.
16. **Users and rights** (*Users & account*). Every account has a level on every project, plus exceptions for single projects:
    - *No access*, *Read only* (see the board, issues, chat, runs, code, and clone) or *Read & write* (issues, comments, chat, merges, project settings, repositories and mirrors, which machines work on the project, pushing).
    - An exception sets another level on one project, up or down: e.g. read everywhere but write on one project, or no access by default and read on one project. Projects someone can't read don't appear for them at all (lists, machines' sessions, questions, live updates).
    - *Admin*: everything on every project, plus users, machines, the join token, agent sign-ins, server settings, creating and deleting projects. Creating a project also works for anyone with read & write on every project.

    Accounts that existed before rights were introduced are admins. At least one admin always remains.

### Your own agents (MCP)

Agents outside mgent (Claude Code, Codex or Gemini on your laptop, scripts) connect with an **access token** (*Users & account → Access tokens for agents*):

- **Read only**: list projects, issues, chat, artifacts and machines.
- **Read & write**: also create and update issues, comment (passed on live to the agent working on the issue) and post to the chat or the project assistant.

Tokens are limited exactly like users, and stored the same way: a level on every project plus exceptions per project (e.g. a token that can only write to one project). A token belongs to you and never has more rights on a project than your account currently has there (and no admin rights at all), so lowering a user's rights lowers their tokens at once. It can't manage users or tokens. What an agent writes is signed with the token's name. Tokens can expire and can be revoked at any time; admins see and can revoke everyone's.

The page shows the setup line for each CLI when you create a token, e.g.:

```sh
claude mcp add --transport http -s user mgent https://<server>/mcp --header "Authorization: Bearer mga_…"
codex mcp add mgent --url https://<server>/mcp --bearer-token-env-var MGENT_TOKEN   # with MGENT_TOKEN=mga_… set
gemini mcp add -s user -t http -H "Authorization: Bearer mga_…" mgent https://<server>/mcp
```

The endpoint is MCP over streamable HTTP, stateless and JSON-only. The same token works for git (any username, the token as the password; pushing needs read & write) and as `Authorization: Bearer` for the REST API.

### Artifacts

Agents are told to publish builds there as archives, never in git, named `builds/<project>-<version or issue-N>-<os>-<arch>.tar.gz` (or `.zip` for Windows), and to fetch inputs other agents produced from the store instead of rebuilding them. In an agent session:

```sh
mgent artifact put dist/game builds/game-1.2-linux-amd64 -m "release build of 3f2a1c"   # a directory is packed as .tar.gz
mgent artifact get builds/game-1.2-linux-amd64.tar.gz out/ -x                       # -x extracts
mgent artifact ls builds/
mgent artifact rm datasets/old.parquet
```

- Uploads stream to disk with a SHA-256 checksum. Downloads resume and are verified.
- An upload made by an agent is linked to its issue and noted there with 📦, and appears in the issue panel.
- The same name replaces the previous file, so put the version or issue number in the name.
- The **Artifacts** tab lists, searches, uploads (drag & drop) and downloads.
- On an enrolled machine you can use the store yourself: `mgent-runner artifact get <name> --project <slug>`.
- A machine can only access the projects it is assigned to.
- Files live in `<data>/artifacts/<project-id>/`. The size limit per file is 100 GB; change it with `MC_ARTIFACT_MAX_GB`. Deleting a project moves its artifacts to the trash folder.
- Behind a reverse proxy, allow large request bodies (e.g. nginx `client_max_body_size 0;`).

### Status messages from scripts on a machine

Scripts on an enrolled machine (a deploy hook, a cron job) can post to the chat of a project the machine is assigned to, with the machine's own token:

```sh
mgent chat post --project sharplight "deployed $(git rev-parse --short HEAD)"
echo "deploy FAILED at step migrate: $err" | mgent chat post --project sharplight -
mgent chat post --to fedora-ws/3f2a "staging DB is back"     # only that agent (or --to <machine>: that machine's agents)
```

`mgent` is a link to `mgent-runner` in `~/.local/bin` (created by the installer, or by the runner when it starts; `mgent-runner chat post …` works too). The token is read from `~/.mgent/credentials.json` (or `~/.multiclaude/`); in agent sessions the project comes from `MGENT_PROJECT`, elsewhere pass `--project`. The command exits with 0 when posted, 1 when the server refuses (the error is printed), 2 for usage errors.

Without the CLI:

```sh
curl -X POST -H "Authorization: Bearer $(jq -r .token ~/.mgent/credentials.json)" -H "Content-Type: application/json" \
  -d '{"message":"deployed v1.2"}' https://<server>/api/runner/projects/sharplight/chat
# → 201 {"id": 123, "delivery": "posted and delivered live to: …"}
```

`POST /api/projects/<slug>/chat` accepts the same request. Body: `message` (required) and `to` (optional: an agent id like `fedora-ws/3f2a` or a machine name). Other fields, such as an author, are ignored.

- The message appears under the machine's name, marked ⚙️ **machine script**, live in the web UI, and is injected into the project's running agent sessions (or only the `to` recipient) like an agent's `post_chat`. It doesn't start new sessions and isn't sent to the project assistant.
- Write only: the machine token gives no chat reading, issues, projects or admin through this.
- Limits: 1–4000 characters per message (400 otherwise), 30 messages per machine per hour (429 with `Retry-After`).
- 403 for a project the machine isn't assigned to, 401 for a bad token or a removed machine.
- Each message is logged on the server: `audit: chat message <id> from machine <name> (<id>) to project <slug>, …`.

### Machines with several GPUs

Every GPU is detected individually: model, memory, device number, architecture (Blackwell, Hopper, Ada Lovelace, CDNA3, …), compute capability (`sm_120`) or AMD target (`gfx942`), and driver. The runner also reports the CUDA version the driver supports, the CUDA toolkit (`nvcc`), the ROCm version and CPU instruction sets (AVX-512, AMX, SVE, …). Agents see all of this for their own machine and for every other machine. GPUs are handed out **exclusively per session**, so several GPU agents can run on one machine without fighting over a card:

| `requires` | Gets |
|---|---|
| `gpu` (or `cuda`, `nvidia`, `rocm`, `mps`) | 1 GPU |
| `gpus:N` | N GPUs on the same machine (DDP, model parallelism) |
| `vram:N` | only GPUs with at least N GB memory |
| `blackwell`, `hopper`, `ada`, `ampere`, `cdna3`, … | only GPUs of that architecture |
| `sm_90` / `sm>=80` | exact / minimum NVIDIA compute capability |
| `gfx942` | that AMD target |

- The session sees only its GPUs (`CUDA_VISIBLE_DEVICES` / `HIP_VISIBLE_DEVICES`), and its prompt says which GPUs it has, how many the machine has, and how to use them (e.g. `torchrun --nproc_per_node=N`, Docker `--gpus "device=…"`).
- Agents are told which architectures to compile for (`TORCH_CUDA_ARCH_LIST`, `CMAKE_CUDA_ARCHITECTURES`, `nvcc -gencode …`, `--offload-arch`).
- The smallest suitable GPUs are used first, keeping big ones free for big jobs. An issue waits until enough GPUs are free.
- Sessions that didn't ask for a GPU only see GPUs that were idle when they started, and are told those aren't reserved for them.
- Agents know every machine's GPU count and are encouraged to split work into 1-GPU issues (e.g. sweeps) when possible.
- *Machines* shows each GPU with the issue using it; **reserve** takes a single GPU out of scheduling (e.g. for your own work). Set *Parallel agents* to at least the number of GPUs so all can be used.

### Several repositories

A project starts with one repository, `/git/<slug>.git`. Add more under *Settings → Repositories & mirrors* (empty or imported from a URL); each is served at `/git/<slug>/<name>.git` with LFS, and the *Code* tab has a repository picker.

- Agents get **all repositories checked out side by side** (`<workspace>/<repo>/`), with each repository's description and default branch in their prompt.
- An issue uses branch `issue-N` in every repository it changes. On approval the server merges **all of them together, or none**: if one conflicts, nothing is merged and the issue goes back with instructions.
- Runners older than this feature only check out the primary repository; they update themselves automatically once the server runs a release.

### GitHub mirrors

Each repository can have mirrors: one-way copies the server pushes to after every push and merge (and retries every 10 minutes). Agents are told about them and never push to them directly.

- **Target**: `owner/name` (GitHub) or any `https://…git` URL. mgent can create the GitHub repository for you, private or public.
- **Credentials**: a server-wide GitHub token (*Users & account → GitHub*; only ever sent to github.com) or a token per mirror/import. Fine-grained tokens need *Contents: read & write*, plus *Administration: read & write* to create repositories.
- **Mode**:
  - *two-way sync* (default): before every push the server fetches the mirror's default branch. New commits there (e.g. pull requests merged on GitHub) are fast-forwarded or merged in, and announced in the project chat. If both sides conflict, the mirror's state is put on branch `upstream/<branch>` and a high-priority issue asks an agent to merge it; pushing resumes once that is merged.
  - *push only*: default branch + tags, fast-forward only; fails if the mirror has commits the server doesn't.
  - *push all (forced)*: every branch and tag, overwriting the mirror.
- **Taking over an existing GitHub project**: create the project with *Import existing git repository* = `owner/name` and a token, and leave *Keep it in sync both ways* checked. History, branches, tags and LFS objects are imported, the default branch is taken over, and the GitHub repository stays the public face of the project. Add further repositories (e.g. a private enterprise one) the same way under *Settings → Repositories & mirrors*.
- **Issues** (the project's *GitHub* tab, shown when it has an enabled GitHub mirror): lists the open issues of every GitHub mirror of the project. Nothing is imported by itself; you read and pick what becomes a task. The token needs *Issues: read & write*. From then on the two are in sync (checked every minute, every 10 minutes without a token):
  - *GitHub → task*: comments, title/description edits, close (→ Done) and reopen (→ To do). Only what owners, members and collaborators do is applied automatically. Anything by others, including the author of the issue, waits on the task until you approve it; agents can't see it before. A text edited on both sides also waits for your decision. Deleted comments stay on the task.
  - *Task → GitHub*: Done closes the issue and leaving Done reopens it; your comments if you tick *Also post on GitHub*; and the agent's completion summary once its work is merged, with @mentions and task numbers defused. Everything else (runs, reviews, blocks, internal comments) stays here.
  - *Unlink* on the task stops the sync; pausing or removing the mirror pauses it.
- **Visibility** is detected; for **public** mirrors agents are warned that everything they commit becomes public.

Moving an issue out of *In progress*/*Review* on the board cancels the agent working on it.

## How it works

- **Server** (`cmd/mgent-server`, Go, single static binary plus an embedded UI):
  - SQLite in WAL mode.
  - Git through `git http-backend`.
  - LFS via the batch API with basic transfers, stored under `/data/lfs`.
  - Merges are computed in the bare repo with `git merge-tree --write-tree`, with no worktree needed.
  - The UI receives live updates over Server-Sent Events.
- **Runner** (`cmd/mgent-runner`):
  1. Long-polls the server for commands (`assign`, `message`, `cancel`).
  2. For each assignment, prepares a reusable checkout.
  3. Runs the agent: `claude -p` (stream-json), `codex app-server`, or `copilot`/`gemini --acp`. Events are translated to one format, so everything else is the same for all of them. See `docs/design/backends.md`.
  4. Streams every event to the server, then pushes the branch.
  5. Registers itself as an MCP server for that session (`mgent-runner mcp`), which forwards tool calls to the server.
- **Prompts** are built on the server (`internal/server/prompts.go`), so changing agent behaviour never requires updating the machines.
- If a machine disappears for 90s, or its runner restarts, its work is released back to the queue.

### API

Everything the UI does goes through a JSON API under `/api/…` (see `internal/server/server.go` for the routes), so you can script it with Basic auth or an access token, e.g.:

```sh
curl -u admin:PASSWORD -XPOST https://<server>/api/projects/my-game/issues -d '{"title":"Fix jump","priority":"high","requires":["gpu"]}'
curl -H "Authorization: Bearer mga_…" https://<server>/api/projects/my-game/issues
```

The same rights apply as in the UI: reading a project needs read, changing it write, administration an admin.

## Limits & notes

- Releases: `make release V=v0.2.0` tags and pushes; GitHub Actions tests, builds the multi-arch image and creates the release.
- Rights are stored in one SQLite table, `access(subject, project_id, level)`, for users (`user:<id>`) and tokens (`token:<id>`); `project_id` 0 is the level on every project. mgent's own agents act with their machine's token (they can work on every project the machine is assigned to), so only enroll machines you trust.
- Runners support Linux and macOS. On Windows, use WSL.
- The cost shown is Claude Code's API-equivalent estimate. On subscriptions it's informational only. The other CLIs report tokens but no cost, so they count as $0.
- Messages reach a running Claude or Codex turn immediately. Copilot and Gemini get them when their current turn ends (their protocol would cancel the turn). `ask_human` blocks for at most 90 seconds at a time on Copilot and 9 minutes on Gemini; the agent can keep waiting with `wait_for_answer`.
