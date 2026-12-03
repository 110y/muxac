# muxac

**Multiplexer for Agentic Coding tools**

## Overview

`muxac` provides five primitive features to manage sessions of Agentic Coding tools:

- `muxac new`: Creating a new session
- `muxac list`: Listing all sessions with their status
- `muxac attach`: Attaching to an existing session
- `muxac send`: Sending a message to the agent of an existing session
- `muxac remove`: Removing an existing session

Using these primitives, you can also build your own tools like a dashboard or UI on top of `muxac`.

For example, the creator of `muxac` uses it with [fzf](https://github.com/junegunn/fzf) and [Neovim](https://github.com/neovim/neovim) to switch between sessions of Claude Code while previewing them as shown below:

[![asciicast](https://asciinema.org/a/Nfg2NY8Jhdf9cMvy.svg)](https://asciinema.org/a/Nfg2NY8Jhdf9cMvy)

## Usage

```bash
# Create a new Agentic Coding session for the current directory with an Agentic Coding tool command like `claude`.
# (You can use arbitrary arguments or options for the command as usual.)
$ muxac new claude

# You can detach from the session by pressing `Ctrl+b d`.

# List all sessions with their status.
$ muxac list

DIRECTORY               NAME     STATUS   UPDATED
/path/to/workspace-1    default  running  2026-07-06T09:12:31.201Z
/path/to/workspace-2    foo      waiting  2026-07-06T09:10:05.847Z
/path/to/workspace-3    bar      idle     2026-07-06T08:55:12.006Z

# Attach to an existing session for the current directory.
$ muxac attach

# Create a session without attaching to it, such as from a script or from an agent in another session.
$ muxac new --detach --name task --dir /path/to/workspace claude

# Send a message to the agent of a session, as if you pasted it there and pressed Enter.
# It waits for the agent to be ready for the message, and fails if the agent waits for an answer, such as a permission.
$ muxac send --name task --dir /path/to/workspace "Fix the failing tests"

# Read a long or multi-line message from the standard input.
$ muxac send --name task --dir /path/to/workspace - < prompt.md
```

| Status | Description |
|--------|-------------|
| `running` | The agent is actively processing |
| `waiting` | The agent is waiting for a user response |
| `idle` | The agent is idle |

## Installation

Download the binary from the [release page](https://github.com/110y/muxac/releases).

`muxac` runs the sessions itself and needs nothing else installed. Each session runs in a `muxac server` process of its own, which listens on a socket in `/tmp/muxac-<uid>` and keeps the status of the session up to date.

### Environment Variables

| Variable | Description |
|----------|-------------|
| `MUXAC_PREFIX` | Prefix key of the key bindings, such as `C-o` (default: `C-b`) |
| `MUXAC_HISTORY_LIMIT` | Number of lines that went off the screen a session keeps, and shows again in the scrollback of the terminal that attaches (default: `10000`) |
| `MUXAC_TMPDIR` | Directory to make the directory of the sockets in (default: `/tmp`) |

### Setup

<details>
<summary>Claude Code</summary>

Use Claude Code v2.1.295 or later (for OSC 7501).

> **Note:** Setting `CLAUDE_CODE_DISABLE_TERMINAL_TITLE` also disables OSC 7501, and muxac then cannot track the session's status.

</details>

<details>
<summary>Codex</summary>

Add the following hook configuration to your Codex settings file (e.g. `~/.codex/config.toml`):

```toml
[[hooks.SessionStart]]
[[hooks.SessionStart.hooks]]
type = "command"
command = "muxac hook"

[[hooks.UserPromptSubmit]]
[[hooks.UserPromptSubmit.hooks]]
type = "command"
command = "muxac hook"

[[hooks.PreToolUse]]
[[hooks.PreToolUse.hooks]]
type = "command"
command = "muxac hook"

[[hooks.PostToolUse]]
[[hooks.PostToolUse.hooks]]
type = "command"
command = "muxac hook"

[[hooks.PermissionRequest]]
[[hooks.PermissionRequest.hooks]]
type = "command"
command = "muxac hook"

[[hooks.Stop]]
[[hooks.Stop.hooks]]
type = "command"
command = "muxac hook"
```

> **Note:** Codex requires you to trust each command hook before it will run. Open Codex once and run the `/hooks` slash command to review and trust the new `muxac hook` entries. Until trusted, the hooks are skipped and status monitoring will not work.

</details>

<details>
<summary>Gemini CLI</summary>

Add the following hook configuration to your Gemini CLI settings file (e.g. `~/.gemini/settings.json`):

```json
{
  "hooks": {
    "BeforeAgent": [
      {
        "matcher": "",
        "hooks": [
          {
            "type": "command",
            "command": "muxac hook"
          }
        ]
      }
    ],
    "BeforeTool": [
      {
        "matcher": "",
        "hooks": [
          {
            "type": "command",
            "command": "muxac hook"
          }
        ]
      }
    ],
    "AfterAgent": [
      {
        "matcher": "",
        "hooks": [
          {
            "type": "command",
            "command": "muxac hook"
          }
        ]
      }
    ],
    "SessionStart": [
      {
        "matcher": "",
        "hooks": [
          {
            "type": "command",
            "command": "muxac hook"
          }
        ]
      }
    ],
    "SessionEnd": [
      {
        "matcher": "",
        "hooks": [
          {
            "type": "command",
            "command": "muxac hook"
          }
        ]
      }
    ],
    "Notification": [
      {
        "matcher": "",
        "hooks": [
          {
            "type": "command",
            "command": "muxac hook"
          }
        ]
      }
    ]
  }
}
```

</details>

<details>
<summary>GitHub Copilot CLI (Not yet supported, coming soon...)</summary>
</details>

<details>
<summary>OpenCode (Not yet supported, coming soon...)</summary>
</details>

## Command Reference

### `muxac new`

Creates a new session and launches the specified agentic coding tool.

```bash
$ muxac new [--name <name>] [--dir <path>] [--env KEY=VALUE ...] [--detach] <command>
```

| Flag | Description |
|------|-------------|
| `--name <name>` | Session name (default: `default`) |
| `--dir <path>` | Working directory (default: current directory) |
| `--env KEY=VALUE` | Environment variables to pass to the session (can be specified multiple times) |
| `--detach`, `-d` | Create the session without attaching to it. It needs no terminal, so a script or an agent in another session can create sessions |

Detach from the session by pressing `Ctrl+b d` (press `Ctrl+b Ctrl+b` to send `Ctrl+b` itself to the session). `MUXAC_PREFIX` sets another prefix key than `Ctrl+b`.

A session created with `--detach` has a size of 80x24 until a terminal attaches to it.

### `muxac list`

Lists all `muxac` sessions with their status. The `UPDATED` column shows the last update time of each session as a UTC timestamp in ISO 8601 format, so the output can be sorted lexicographically by that column (e.g. with `sort`).

```bash
$ muxac list [--no-header] [--json]
```

| Flag | Description |
|------|-------------|
| `--no-header` | Omit the header row |
| `--json` | Output in JSON format |

```bash
$ muxac list
DIRECTORY          NAME     STATUS   UPDATED
/home/user/myapp   default  running  2026-07-06T09:12:31.201Z
/home/user/api     backend  waiting  2026-07-06T09:10:05.847Z
```

### `muxac attach`

Attaches to an existing session.

```bash
$ muxac attach [--name <name>] [--dir <path>]
```

| Flag | Description |
|------|-------------|
| `--name <name>` | Session name (default: `default`) |
| `--dir <path>` | Working directory (default: current directory) |

### `muxac send`

Sends a message to the agent of an existing session, as if it were pasted into the session and submitted with Enter.

```bash
$ muxac send [--name <name>] [--dir <path>] [--timeout <duration>] [--no-submit] [--force] [--] <message | ->
```

| Flag | Description |
|------|-------------|
| `--name <name>` | Session name (default: `default`) |
| `--dir <path>` | Working directory (default: current directory) |
| `--timeout <duration>` | How long to wait for the agent to be ready, and for the messages sent to it before to be taken, such as `30s` or `5m`; `0` waits as long as it takes (default: `1m`) |
| `--no-submit` | Type the message without submitting it |
| `--force` | Send the message right away, whatever the status of the agent, without checking that it takes it: for a program that never reports its status. The message is typed into whatever the program shows, such as a dialog |

The message is read from the standard input if it is `-`. It may hold newlines and tabs, but no other control characters, so that it can never act on the agent as keys would. It is pasted if the agent asked for pasted text to be told apart from typed keys (bracketed paste mode), as coding agents do, so that its newlines do not submit it line by line, and Enter is pressed once the agent has shown it.

`muxac send` waits for the agent to be ready for the message: to have reported its status since the session started, and to have been idle for a second. A message typed into an agent that is starting can be lost, and one typed into an agent that waits for an answer, such as whether to allow a tool or to trust the directory, would answer it. It then waits for the agent to start working on the message, unless the message is a command starting with `/`, and fails if the agent does not. Messages to a session are sent one at a time.

If a terminal is attached to the session, the message is added to whatever is typed in the prompt already.

### `muxac remove`

Removes an existing session.

```bash
$ muxac remove [--name <name>] [--dir <path>]
```

| Flag | Description |
|------|-------------|
| `--name <name>` | Session name (default: `default`) |
| `--dir <path>` | Working directory (default: current directory) |
