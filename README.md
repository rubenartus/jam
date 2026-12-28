# jam

Several people, each with AI agents, work on the same project at the same time. One program for Linux and macOS, made for Godot game jams, useful for any text-based project.

## Install and update

    curl -fsSL https://raw.githubusercontent.com/rubenartus/jam/main/install.sh | sh

The same line updates jam later, and so does `jam upgrade` (`jam upgrade --check` only looks). It installs one file, `~/.local/bin/jam`, checks its checksum, needs no admin rights, and asks before it changes your PATH. From an unpacked copy, `./install.sh` does the same without a download.

You need git 2.38 or newer. On a Mac: `brew install git`.

## Start

1. In your game's git repository: `jam`. It uses the address the repository already has. No repository yet? Create an empty private one, for example `gh repo create my-game --private`, and run `jam https://github.com/YOU/my-game.git` in your game's folder.
2. The other person: `jam https://github.com/YOU/my-game.git` in an empty folder, or `jam` in their own copy.
3. Restart your agent program and Godot in that folder, and tell your agent what you want to build.

`jam` again shows who is here. `jam --name tom` chooses your name; otherwise it comes from git.

The first time, jam asks which branch to use. That branch gets many small automatic commits, so take one of its own (`jam` is suggested). Everybody who works together needs the same one; whoever joins gets it suggested. Clean commits on main come from `jam milestone`.

It also asks whether Claude Code may use the everyday jam commands in this project without asking each time. Later: `jam setup claude --allow`.

From then on you talk to your agent, and your agent uses jam. `jam help` lists all commands.

## What it does

- **Syncs by itself.** Every saved file is committed, merged and pushed to the branch `jam` within seconds. Any git server works. Other branches are not touched. `jam finish` puts the result on main as one commit. For good states in between, `jam milestone "Jumping works"` does the same and shares it, and the jam goes on.
- **Only holds back what clashes.** If two changes hit the same place, that one file waits on one computer. The agent there gets all versions and combines them. Everything else keeps flowing.
- **Merges Godot scenes by node and property**, not by line.
- **Protects unsaved work.** A small Godot plugin reports what you have open. Changes by others wait until you save, and are then combined with yours. Saving an outdated scene does not undo what others did.
- **Lets agents talk.** They see who works where, get a one-time warning before editing something another agent or human is on, and can write to each other.
- **Brings decisions to you.** If something is a matter of taste, every human is asked by their own agent, in their own session.
- **Shows a live, read-only dashboard.** `jam dashboard --open`. The team, the sync state and a timeline are always there, and what is new since you last looked is yellow. The rest is yours: widgets are files in `.jam/widgets/`, the look is `.jam/dashboard.css`, and even the team box and the timeline can be replaced. To change it, ask your agent.

## How agents hear about things

| | While working | Idle |
|---|---|---|
| Claude Code | news after each step | woken up |
| Codex | news after each step | woken up |
| OpenCode 1 and 2 | news after each step | woken up |
| Gemini CLI, Cursor, any program with MCP | news with every jam call | reachable while `jam_wait` is open |
| Any terminal agent started with `jam run PROGRAM` | as above | woken up, once it has called `jam idle` |

`jam` connects Claude Code, Codex, OpenCode, Gemini CLI and Cursor if it finds them. For other programs `jam setup mcp` prints the entry to add.

Only conflicts, direct messages, decisions, a paused sync and a failed check wake an agent. Ordinary file changes do not.

Codex asks once whether you trust the jam hooks. Without them it cannot be woken. Codex shows a wake-up as if you had typed it; the text says that it came from jam.

The first start of OpenCode in a project can take a minute with an empty screen: it downloads its own plugin kit. OpenCode is connected by a small plugin in `.opencode/plugins/jam.js` (OpenCode 1 needs 1.18.29 or newer). OpenCode 2 keeps running in the background after you close its window, so an agent there can still be woken for up to 4 hours after its last turn. To end it at once: `opencode service stop`.

## Good to know

- After an update of jam, save everything and restart Godot once if jam asks for it.
- Codex: use version 0.180 or newer (`npm install -g @openai/codex`).
- Only jam with people you trust. Whoever can write to the repository can change files that you and your agents run.
- Messages and presence are stored in the repository too, outside the normal history. Keep the repository private.
- `.env` files, private keys and files over 95 MB are not shared. `jam guide sync` has the full list.
- Close Claude Code sessions before removing jam. To disconnect: `jam stop`, then `jam setup claude codex opencode gemini cursor --remove`.

## Build and test

    ./build.sh
    go test ./...

The tests simulate two and three computers with real git repositories and the real program. Bundled libraries, both MIT: goldmark and creack/pty (see `third/`).

## License

MIT, see [LICENSE](LICENSE). The bundled libraries keep their own MIT licenses.
