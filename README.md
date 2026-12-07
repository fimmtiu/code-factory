# code-factory

An AI coding agent manager that automates as much of the software-building process as possible. `code-factory` runs a pool of [Claude Code](https://claude.ai/code) agents that automatically work through your project's tickets — writing code, refactoring, reviewing, and responding to change requests — while you supervise from a terminal UI.

Tickets live in a `.code-factory/` directory inside your repository alongside your code. Each ticket gets its own git branch and worktree, so agent work is always isolated and reviewable before merging.

---

## Ticket phases

Each ticket moves through three phases of work:

| Phase | What the agent does |
|-------|-------------------|
| `implement` | Writes specs first, then implements the ticket |
| `refactor` | Refactors and cleans up the resulting code |
| `review` | Reviews the refactored changes and makes change requests |

You approve each phase transition. After each phase, if any change requests are open on the ticket, a `/cf-respond` run is interleaved to apply them before the ticket can move on. When the final `review` phase is approved with no open change requests, the ticket's branch is rebased onto its parent project's worktree (or a top-level project branch) and the parent is fast-forwarded to the rebased tip, producing linear history with no merge commit. The worktree is then removed.

---

## Getting started

### Prerequisites

- Go 1.21+
- [Claude Code](https://claude.ai/code) installed and authenticated
- A git repository to work in

### Install

```sh
$ git clone https://github.com/fimmtiu/code-factory
$ cd code-factory
$ make install
```

This builds and installs three binaries to `~/bin/` and installs the Claude Code skills to `~/.claude/skills/`. To install the binaries to a different directory, specify `INSTALL_DIR` on the command line:
```sh
$ INSTALL_DIR=/usr/local/bin make install
```

### Set up a repository

```sh
$ cd your-project
$ cf-tickets init
```

This creates `.code-factory/` with a default `settings.json`. Edit `settings.json` to configure your editor and terminal:

```jsonc
{
  "editor": "cursor",
  "terminal": "iterm2",
  "terminal_theme": "tan",
  // ...
}
```

Currently supported editors are `cursor` and `vscode`, and supported terminals are `iterm2`, `terminal` (macOS Terminal.app), `cmux`, and `orca`. PRs to add more are welcome! ([Orca](https://github.com/stablyai/orca) only opens worktrees it already manages, so import the repository into Orca first.) You can also set `terminal_theme` to `"dark"`, `"light"`, or `"tan"` to match your terminal background. (For more settings, see [the `code-factory` README](cmd/code-factory/README.md).)

## Using code-factory

It's best to use a higher-level model (at least Opus) when you're planning the work, so run `/model opus` in Claude's terminal UI before you start running any skills.

**Step 1: Write a specification.** Create a markdown document that describes in detail what you want your new program or feature to do.

**Step 2: Revise the specification.** Open a Claude agent and run the `/cf-clarify` skill on your specification to have it identify parts of your specification that are unclear or contradictory.
```
/cf-clarify @doc/design.md
```

You can address its comments manually, or just ask it to update the specification with its suggestions. When you're ready, proceed to...

**Step 3: Make tickets.** In your Claude agent, run the `/cf-project` skill on the specification to decompose it into projects, subprojects, and tickets.
```
/cf-project @doc/design.md
```

**Step 4: Start code-factory.**
```sh
$ code-factory
```
Workers will immediately start claiming and working on idle tickets.

**Step 5: Keep a watchful eye on it.** When a worker needs to ask you for permission to run a command, you'll get a macOS notification.
![Screenshot of notification](img/os_notification.png)

On the Commands view, that ticket will be at the top of the list in the `needs-attention` state. Hit Enter on the ticket to see what command it's trying to run, then choose whether to approve or deny it.

When a ticket is ready to merge, you get a notification and the ticket shows up in the Commands view in the `user-review` state. (Set `only_prompt_on_merge` to `false` in `settings.json` to stop after each phase instead.) A ticket also goes to `user-review` when a worker has a problem with it, for example an implement run with no commits. Inspect the work:

* Hit Enter to see all the agent logs and change requests for the ticket
* Hit `g` to inspect the commits on that ticket's worktree
* Hit `t` to open a terminal in the ticket's worktree
* Hit `e` to open an editor window in the ticket's worktree

If you're satisfied with the changes, press `a` to approve the changes and push the ticket to the next phase. If you add change requests first, an agent responds to them before the ticket goes to the next phase.

---

## Terminal UI

The TUI has five views (switch with F1–F5 or Shift+Tab):

- **F1: Projects** — Hierarchical tree of all work units, with a status pane and detail view. Press Enter on a ticket to see its change requests and logfiles.
- **F2: Commands** — Actionable tickets waiting for your input (`needs-attention`) or review (`user-review`). Press A to approve, R to respond to an agent question, D to open a debug prompt, P to pause or unpause all workers.
- **F3: Workers** — Live view of each agent worker: what it's doing, and a log of its work. Press P to pause or unpause all workers.

Pausing lets each worker finish the ticket it is on and then stop claiming new work. While the pool is paused, a bold `PAUSED` badge appears at the right end of the view tab bar.
- **F4: Diffs** — Allows you to interactively look through a ticket's commit history and examine the code that's being generated. In a diff, press `/` to search, `n` and `p` to go to the next and previous match, and Esc to close the search.
- **F5: Log** — Timestamped history of all worker actions with access to raw agent logfiles.

Here are some screenshots, though the terminal UI is in flux and these will be out of date quickly.

| Projects view | Agent logs | Change requests |
|    :---:      |     :---:  |    :---:        |
| ![Screenshot of projects view](img/projects_view.png) | ![Screenshot of agent logs dialog](img/agent_logs.png)  | ![Screenshot of change requests dialog](img/change_requests.png) |

| Commands view | Workers view | Log view |
|    :---:      |     :---:  |    :---:        |
| ![Screenshot of commands view](img/commands_view.png) | ![Screenshot of workers view](img/workers_view.png)  | ![Screenshot of log view](img/log_view.png) |

| Diffs view (commits) | Diffs view (diff) |   |
|    :---:      |     :---:  |    :---:        |
| ![Screenshot of commit list](img/diffs_view_commits.png) | ![Screenshot of code diff](img/diffs_view_diff.png)  |  |

---

## Binaries

| Binary | Purpose |
|--------|---------|
| `code-factory` | Terminal UI agent manager — the main program |
| `cf-tickets` | CLI for managing projects, tickets, and change requests |
| `cf-testdata` | Generates test data for UI development and testing |

See each binary's README in `cmd/` for full documentation.

---

## Claude Code skills

The `skills/` directory contains Claude Code skills that are installed to `~/.claude/skills/` by `make install`. These are used by agent workers during the refactor and review phases, and by `/cf-respond` runs interleaved between phases to apply change requests:

| Skill | Trigger | Purpose |
|-------|---------|---------|
| `cf-summary` | `/cf-summary` | Get oriented in a codebase you're not familiar with |
| `cf-clarify` | `/cf-clarify` | Identify underspecified parts of a design document |
| `cf-project` | `/cf-project` | Decompose a large project into tickets |
| `cf-refactor` | `/cf-refactor` | Scan and refactor recent changes for code smells |
| `cf-review` | `/cf-review` | Thorough multi-perspective code review |
| `cf-respond` | `/cf-respond` | Apply change requests to a ticket's worktree |

Even if you don't end up using this tool, there are a lot of good bits in the skills that I suggest you steal.

---

## Development

```sh
$ make build    # Build all three binaries
$ make test     # Run the test suite
$ make lint     # Run go vet and gofmt
$ make clean    # Remove built binaries
$ make install  # Build, install to ~/bin/, and install skills
```

For UI testing without running real agents:

```sh
$ cf-testdata --reset       # Delete all existing tickets and generate test data
$ code-factory --mock       # Run with fake workers
```

---

## Repository layout

```
cmd/
  code-factory/   Terminal UI agent manager
  cf-tickets/     CLI management tool
  cf-testdata/    Test data generator
internal/
  config/         Settings loading and validation
  db/             SQLite database layer
  gitutil/        Git worktree operations
  models/         Domain types (WorkUnit, ChangeRequest, etc.)
  storage/        Path utilities and .code-factory/ initialisation
  ui/             Bubbletea terminal UI
  util/           Shared utilities (editor, clipboard, terminal)
  worker/         Agent worker pool and ACP integration
  workflow/       Ticket approval and phase-transition logic
skills/           Claude Code skills for working with code-factory projects
```

# TO DO

* Support for more editors. (Currently we only support VS Code and Cursor.)

* Fix the hard-coded file path for the terminal notifications' app icon image.

* Automatically attempt to use Claude to do merge conflict resolution before foisting it off on the user to fix.

* Create a tool for examining permissions requests and auto-approving them if they're safe.

* Find a smooth way to handle viewing multiple change requests on the same line.

* Markdown parsing & formatting for CR descriptions, log files.

* Make `cf-refactor` generate better commit messages.
