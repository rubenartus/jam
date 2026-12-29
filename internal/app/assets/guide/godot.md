# Godot

jam installs a small plugin in `addons/jam` and enables it. It tells jam which scene and script the human has open, what is selected and what is unsaved, and it reloads files that others changed. Requires Godot 4.3 or newer; unsaved files are detected most reliably from 4.7 on. Exported games do not contain it.

- A scene that is open with unsaved changes is never overwritten. Changes by others wait, and are combined with the human's version when they save.
- Before you edit a scene file that the human has open with unsaved changes, jam stops you once. Better ways: a script, a new scene that gets instanced, or a tool that works inside the open editor (a Godot MCP server).
- A scene that was open while a newer version arrived may be saved in its old state. jam notices this and combines both, so nobody's work is lost.
- After you edit an open scene without unsaved changes, the editor reloads it by itself.
- Keep scenes small. One scene per enemy, per platform, per screen.
- When you write `.tscn` by hand, keep existing `unique_id` values. jam uses them to recognise nodes.
- Commit nothing from `.godot/`; it is a cache and already ignored.
- If jam says Godot runs an older version of its plugin: ask your human to save everything and restart Godot once.
- To do without the plugin: turn it off in Project Settings > Plugins. This counts for the whole team, and unsaved work is then not protected. `jam setup godot` brings it back.
- Scripts that run inside the editor (`@tool`, editor plugins) are not replaced while Godot has them loaded, because that can crash it. A teammate's new version arrives when Godot is closed. Before you edit one here, let your human save and close Godot.
