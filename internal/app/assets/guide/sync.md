# How syncing works

- The shared address can be any git server: GitHub, your own machine over SSH, a folder on a network drive. jam pushes to it and looks for news every few seconds (`jam set poll 1` for faster).
- Everything happens on the branch `jam`. Your other branches are never touched. `jam finish` puts the result as one commit on main. That is for the end. For a good state in between: `jam milestone "Jumping works"`; it is pushed at once and everyone just keeps working. `jam milestone` alone lists them. Do it when your human asks, and check first that the game runs.
- Merging happens outside your folder. Conflict markers never appear in your files.
- Claims, messages and presence travel next to the branch, in `refs/jam/peers/`. They do not show up in the history or in the list of branches. Whoever can read the repository can read them.

What is not shared:
- whatever `.gitignore` lists, and `.jam/local/`
- files that look like secrets (`.env`, private keys, `credentials.json` and the like). `jam set secrets yes` changes that on this computer.
- files over 95 MB, unless Git LFS handles them
- folders that are git repositories of their own
- `.claude/settings.local.json` and jam's own plugin for OpenCode, which fit only one computer
- a second file whose name differs only in upper and lower case (renaming `Player.gd` to `player.gd` is fine and is shared)
- files a program is still writing: they follow as soon as they are complete
- Git LFS files, on a computer without git-lfs
- files that are only in iCloud at the moment

If a shared file needs the place of something that was only here, such as an ignored folder, yours is moved to `.jam/local/kept/`.

Files that make programs start something by themselves (`.claude/settings.json`, `.mcp.json`, `.codex/`, `.opencode/`, `.cursor/`, `.gemini/`, `.vscode/tasks.json`) are shared, but a new version from somebody else waits as a conflict until your human has seen it and agrees.

When jam stops and asks:
- the shared state has paths no project may have: look at the last commits on the git server
- many files vanished at once: `jam restore --deleted` or `jam resume --allow-deletes`
- the folder is on another branch, or a git merge or rebase is running: finish that and it continues
- `git stash pop` or `git merge --squash` left conflict markers: correct the file and run `git add FILE`
- someone force-pushed: `jam resume --accept-remote`

Undo: `jam history FILE`, then `jam restore FILE VERSION`. A version that was replaced before it was recorded is in `.jam/local/kept/`.

Find silent breakage: `jam set check "godot --headless --path . --quit"` runs after others' changes arrive, and tells an agent when it starts to fail.
