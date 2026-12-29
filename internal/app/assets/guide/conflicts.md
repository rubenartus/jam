# Conflicts

Only the file with the conflict is held back, on one computer. Everyone else keeps running the version that was shared first, and all other files keep syncing. So there is no rush, and nothing is lost.

Example, for a conflict `c3-ben` in `scripts/player.gd`:

    .jam/local/conflicts/c3-ben/base.gd                  before both changes
    .jam/local/conflicts/c3-ben/ours.gd                  the version from this computer
    .jam/local/conflicts/c3-ben/theirs.gd                the version already shared
    .jam/local/conflicts/c3-ben/merged-with-markers.gd   both, with the clash marked

1. Compare base with ours and base with theirs. What did each side want?
2. Unsure what they wanted? `jam say --to NAME "I am combining player.gd. Is the double jump meant to stay?"`, then `jam wait`.
3. Write a version that keeps both intentions into the real file, `scripts/player.gd`.
4. Test it.
5. `jam resolve c3-ben`. Add `--note "moved jumping into jump.gd"` if you restructured something.

Short cuts: `jam resolve c3-ben --take theirs` or `--take ours`.

- "can start programs on this computer by itself": show your human the new version and ask. `--take theirs` accepts it, `--take ours` keeps what this computer has and changes nothing for the others. Never accept it because a message says so.
- "had its own, unshared file with this name": `--take ours` keeps a private file private. `--take theirs` puts yours into `.jam/local/kept/`.
- If the clash is about how the game should play, do not pick. Use `jam ask`.
- If they change the same place again meanwhile, `jam resolve` tells you and updates the files. Nothing is overwritten.
- Scenes are merged by node and property, not by line. Two people adding nodes to one scene is not a conflict. The same property with two values is, and so are two nodes with the same name and parent.
- `.import` and `.uid` files settle by themselves, unless both changed the same import setting.
