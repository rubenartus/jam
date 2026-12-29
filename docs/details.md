# Details

## First start

The first time, jam asks which branch to use. That branch gets many small automatic commits, so take one of its own (`jam` is suggested). Everybody who works together needs the same one; whoever joins gets it suggested. Clean commits on main come from `jam milestone`.

It also asks whether Claude Code may use the everyday jam commands in this project without asking each time. Later: `jam setup claude --allow`.

The installer puts one file in `~/.local/bin`, checks its checksum, needs no admin rights and asks before it changes your PATH. The checksum finds a damaged download. It comes from the same place as jam, so it does not help if that GitHub account is taken over. git must be 2.38 or newer.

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
- Settings that make agent programs or editors start something by themselves (hooks, MCP servers, tasks) are shared too, but on each computer a new version waits until its human agrees.
- Messages and presence are stored in the repository too, outside the normal history. Keep the repository private.
- `.env` files, private keys and files over 95 MB are not shared. `jam guide sync` has the full list.
- Close Claude Code sessions before removing jam. To disconnect: `jam stop`, then `jam setup claude codex opencode gemini cursor --remove`. Settings files that nobody else changed since are then exactly as they were before jam.

## In the terminal

`jam` alone opens a live view: the team, open conflicts and questions, and a timeline. Keys: `m` message, `a` answer, `s` milestone, `p` pause, `d` dashboard, `q` close. `jam say`, `jam answer`, `jam resolve` and `jam set` ask for what you leave out.

Agents, pipes and `--json` get plain text. `JAM_PLAIN=1` gives it to you too, `NO_COLOR=1` only drops the colours. With a screen reader, set `ACCESSIBLE=1`: plain lines, simple questions, nothing that redraws itself.

## Build and test

    ./build.sh
    go test ./...

The tests simulate two and three computers with real git repositories and the real program. The libraries it uses are in `vendor/`, each with its license.
