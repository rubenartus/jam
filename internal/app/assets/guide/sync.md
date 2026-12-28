# How syncing works

- The shared address can be any git server: GitHub, your own machine over SSH, a folder on a network drive. jam pushes to it and looks for news every few seconds (`jam set poll 1` for faster).
- Everything happens on the branch `jam`. Your other branches are never touched. `jam finish` puts the result as one commit on main. That is for the end. For a good state in between: `jam milestone "Jumping works"`; it is pushed at once and everyone just keeps working. `jam milestone` alone lists them. Do it when your human asks, and check first that the game runs.
- Merging happens outside your folder. Conflict markers never appear in your files.
- Claims, messages and presence travel next to the branch, in `refs/jam/peers/`. They do not show up in the history or in the list of branches. Whoever can read the repository can read them.

What is not shared:
- whatever `.gitignore` lists, and `.jam/local/`
- files that look like secrets (`.env`, private keys). `jam set secrets yes` changes that on this computer.
- files over 95 MB, unless Git LFS handles them
- folders that are git repositories of their own
- a second file whose name differs only in upper and lower case (renaming `Player.gd` to `player.gd` is fine and is shared)

When jam stops and asks:
- many files vanished at once: `jam restore --deleted` or `jam resume --allow-deletes`
- the folder is on another branch, or a git merge or rebase is running: finish that and it continues
- someone force-pushed: `jam resume --accept-remote`

Undo: `jam history FILE`, then `jam restore FILE VERSION`.

Find silent breakage: `jam set check "godot --headless --path . --quit"` runs after others' changes arrive, and tells an agent when it starts to fail.
