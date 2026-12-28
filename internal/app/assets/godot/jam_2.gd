@tool
extends EditorPlugin
## Tells the jam program on this computer what is open and unsaved, and takes in
## files that others changed. Without jam running it does nothing. Nothing is
## sent anywhere else.
##
## This file is never changed once it is out. A newer plugin gets a new file
## name, because replacing a script under a running editor can crash it.

const VERSION := 2
const EVERY := 1.0
const RESOURCES := ["tres", "res", "gdshader", "gdshaderinc", "material", "theme"]

var _http: HTTPRequest
var _timer: Timer
var _busy := false
var _again := false
var _since := 0
var _edited := 0
var _started := 0
var _url := ""
var _token := ""
var _dirty := {} # before Godot 4.7: scenes changed since they were saved
var _todo := {} # files to take in: path -> number jam gave the change
var _acks := {} # taken in, to be reported
var _sent := {}
var _scan := false # a look at the file system is due
var _project := ""
var _saved := {} # what this editor wrote last: path -> checksum


func _enter_tree() -> void:
	_started = int(Time.get_unix_time_from_system() * 1000.0)
	_project = FileAccess.get_file_as_string("res://project.godot")
	_http = HTTPRequest.new()
	_http.timeout = 4.0
	_http.request_completed.connect(_on_reply)
	add_child(_http)
	_timer = Timer.new()
	_timer.wait_time = EVERY
	_timer.autostart = true
	_timer.timeout.connect(_tick)
	add_child(_timer)
	scene_saved.connect(_on_saved)
	resource_saved.connect(func(res: Resource) -> void: _on_saved(res.resource_path))
	project_settings_changed.connect(func() -> void: _saved["res://project.godot"] = FileAccess.get_md5("res://project.godot"))
	get_undo_redo().history_changed.connect(_on_edited)


func _exit_tree() -> void:
	if get_undo_redo().history_changed.is_connected(_on_edited):
		get_undo_redo().history_changed.disconnect(_on_edited)


func _on_saved(path: String) -> void:
	_dirty.erase(path)
	if FileAccess.file_exists(path):
		_saved[path] = FileAccess.get_md5(path)
	_report.call_deferred()


func _on_edited() -> void:
	_edited = int(Time.get_unix_time_from_system() * 1000.0)
	var root := EditorInterface.get_edited_scene_root()
	if root and root.scene_file_path != "":
		if not _dirty.has(root.scene_file_path):
			_dirty[root.scene_file_path] = true
			_report.call_deferred() # at once: jam must not write under an edit


func _find_jam() -> bool:
	# jam writes its address next to the git data, somewhere above the project.
	var dir := ProjectSettings.globalize_path("res://").trim_suffix("/")
	for i in 6:
		var git := dir.path_join(".git")
		if FileAccess.file_exists(git): # a git worktree: the file points to the real place
			var line := FileAccess.get_file_as_string(git).strip_edges()
			if line.begins_with("gitdir: "):
				git = line.substr(8)
				if git.is_relative_path():
					git = dir.path_join(git)
		var f := git.path_join("jam/daemon.json")
		if FileAccess.file_exists(f):
			var d: Variant = JSON.parse_string(FileAccess.get_file_as_string(f))
			if d is Dictionary and d.has("port") and d.has("token"):
				_url = "http://127.0.0.1:%d/api/editor" % int(d.port)
				_token = str(d.token)
				return true
			return false
		var up := dir.get_base_dir()
		if up == dir:
			break
		dir = up
	return false


func _unsaved() -> PackedStringArray:
	var out := PackedStringArray()
	if EditorInterface.has_method("get_unsaved_scenes"):
		for p: String in EditorInterface.call("get_unsaved_scenes"):
			if p != "":
				out.append(p)
	else:
		var open := EditorInterface.get_open_scenes()
		for p: String in _dirty:
			if p in open:
				out.append(p)
	var se := EditorInterface.get_script_editor()
	if se and se.has_method("get_unsaved_files"):
		for p: String in se.call("get_unsaved_files"):
			if p.begins_with("res://"):
				out.append(p)
	elif se: # compare what the open tabs show with what is on disk
		for t in _script_tabs():
			if FileAccess.file_exists(t[0]) and not _todo.has(t[0]) and t[1].text != FileAccess.get_file_as_string(t[0]):
				out.append(t[0])
	# A resource being edited in the inspector, such as a material.
	var res := EditorInterface.get_inspector().get_edited_object() as Resource
	if res and res.resource_path.get_extension() in RESOURCES and _is_edited(res):
		out.append(res.resource_path)
	return out


func _is_edited(o: Object) -> bool:
	return EditorInterface.has_method("is_object_edited") and EditorInterface.call("is_object_edited", o)


func _script_tabs() -> Array:
	var out := []
	for e in EditorInterface.get_script_editor().get_open_script_editors():
		var path := str(e.get_meta("_edit_res_path", ""))
		var base := e.get_base_editor()
		if path.begins_with("res://") and base is CodeEdit:
			out.append([path, base])
	return out


func _tick() -> void:
	_take_in()
	_report()


func _report() -> void:
	if _busy:
		_again = true
		return
	if not _find_jam():
		return
	var root := EditorInterface.get_edited_scene_root()
	var selected := PackedStringArray()
	if root:
		for n: Node in EditorInterface.get_selection().get_selected_nodes():
			if n == root:
				selected.append(str(n.name))
			elif root.is_ancestor_of(n):
				selected.append(str(root.get_path_to(n)))
			if selected.size() >= 8:
				break
	var script := EditorInterface.get_script_editor().get_current_script()
	_sent = _acks.duplicate()
	var body := JSON.stringify({
		"scene": root.scene_file_path if root else "",
		"script": script.resource_path if script and not "::" in script.resource_path else "",
		"selected": selected,
		"unsaved": _unsaved(),
		"edited": _edited,
		"since": _since,
		"pid": OS.get_process_id(),
		"started": _started,
		"plugin": VERSION,
		"godot": Engine.get_version_info().string,
		"acks": _sent,
	})
	_busy = true
	if _http.request(_url, ["Content-Type: application/json", "X-Jam-Token: " + _token], HTTPClient.METHOD_POST, body) != OK:
		_busy = false


func _on_reply(result: int, code: int, _headers: PackedStringArray, body: PackedByteArray) -> void:
	_busy = false
	if result != HTTPRequest.RESULT_SUCCESS or code != 200:
		_since = 0
		return
	for p: String in _sent:
		if _acks.get(p, 0) == _sent[p]:
			_acks.erase(p)
	var d: Variant = JSON.parse_string(body.get_string_from_utf8())
	if not d is Dictionary:
		return
	_since = int(d.next)
	var gens: Dictionary = d.get("gens", {})
	for p: String in d.changed:
		_todo[p] = maxi(int(_todo.get(p, 0)), int(gens.get(p, 0)))
		_scan = true
	if not d.changed.is_empty():
		_take_in()
	if _again:
		_again = false
		_report()


## Takes in what others changed, in the order Godot needs: first it notices the
## files and imports them, then resources and scripts, then the scenes that use
## them, the one in front last.
func _take_in() -> void:
	if _todo.is_empty():
		return
	var fs := EditorInterface.get_resource_filesystem()
	if fs.is_scanning():
		return
	if _scan:
		_scan = false
		fs.scan_sources()
		get_tree().create_timer(0.15).timeout.connect(_take_in)
		return
	if fs.has_method("is_importing") and fs.call("is_importing"):
		return
	var unsaved := _unsaved()
	var open := EditorInterface.get_open_scenes()
	var scenes := PackedStringArray()
	var scripts := false
	for p: String in _todo.keys():
		if p in unsaved:
			continue # jam combines both versions when this is saved
		var ext := p.get_extension()
		if ext in ["tscn", "scn"]:
			if p in open:
				if FileAccess.file_exists(p):
					scenes.append(p)
				else:
					_say("%s was deleted or moved by somebody else. Close its tab; saving would bring it back." % p)
			else:
				_done(p)
		elif p == "res://project.godot":
			_settings()
			_done(p)
		elif not FileAccess.file_exists(p):
			_done(p)
		elif ext in RESOURCES:
			if ResourceLoader.has_cached(p):
				ResourceLoader.load(p, "", ResourceLoader.CACHE_MODE_REPLACE)
			_done(p)
		else:
			scripts = true
	if scripts:
		_scripts(unsaved)
	# Open scenes that contain a changed scene show the old one otherwise.
	for s in open:
		if s in scenes or s in unsaved or not FileAccess.file_exists(s):
			continue
		for dep in ResourceLoader.get_dependencies(s):
			var path := dep.get_slice("::", 2) if "::" in dep else dep
			if _todo.has(path) and path.get_extension() == "tscn" or path in scenes:
				scenes.append(s)
				break
	var front := ""
	if EditorInterface.get_edited_scene_root():
		front = EditorInterface.get_edited_scene_root().scene_file_path
	if front in scenes:
		scenes.remove_at(scenes.find(front))
		scenes.append(front)
	for s in scenes:
		if _todo.has(s) and _saved.get(s, "") == FileAccess.get_md5(s):
			_done(s) # what is there is our own; reloading would only cost the undo history
			continue
		EditorInterface.reload_scene_from_path(s)
		_dirty.erase(s)
		_done(s)
	if not _acks.is_empty():
		_report()


func _done(p: String) -> void:
	# If this editor has written the file since, it did so without knowing the
	# new version. Then jam must not hear that it was taken in: it combines both.
	var mine: bool = _saved.has(p) and FileAccess.file_exists(p) and FileAccess.get_md5(p) == _saved[p]
	if int(_todo.get(p, 0)) > 0 and not mine:
		_acks[p] = _todo[p]
	_todo.erase(p)


func _scripts(unsaved: PackedStringArray) -> void:
	var se := EditorInterface.get_script_editor()
	if se.has_method("reload_open_files"):
		se.call("reload_open_files")
	var shown := {}
	for t in _script_tabs():
		shown[t[0]] = t[1]
	for p: String in _todo.keys():
		if p in unsaved or p.get_extension() in ["tscn", "scn"] or not FileAccess.file_exists(p):
			continue
		var text := FileAccess.get_file_as_string(p)
		if shown.has(p) and shown[p].text != text:
			if se.has_method("reload_open_files"):
				continue # not yet; next time
			var at: Vector2i = Vector2i(shown[p].get_caret_column(), shown[p].get_caret_line())
			var top: float = shown[p].scroll_vertical
			shown[p].text = text
			shown[p].tag_saved_version()
			shown[p].set_caret_line(mini(at.y, shown[p].get_line_count() - 1))
			shown[p].set_caret_column(at.x)
			shown[p].scroll_vertical = top
		if p.get_extension() == "gd" and ResourceLoader.has_cached(p):
			var s := load(p) as GDScript
			if s and s.source_code != text and s != get_script():
				s.source_code = text
				s.reload(true)
		_done(p)


## Godot keeps the project settings in memory and writes all of them when one is
## changed, so new ones have to get into its memory too.
func _settings() -> void:
	var before := ConfigFile.new()
	var now := ConfigFile.new()
	var text := FileAccess.get_file_as_string("res://project.godot")
	if text == _project or now.parse(text) != OK:
		return
	before.parse(_project)
	_project = text
	var any := false
	for sec in now.get_sections():
		for key in now.get_section_keys(sec):
			var value: Variant = now.get_value(sec, key)
			var full := key if sec == "" else sec + "/" + key
			if not before.has_section_key(sec, key) or before.get_value(sec, key) != value:
				if not ProjectSettings.has_setting(full) or ProjectSettings.get_setting(full) != value:
					ProjectSettings.set_setting(full, value)
					any = true
	for sec in before.get_sections():
		for key in before.get_section_keys(sec):
			var full := key if sec == "" else sec + "/" + key
			if not now.has_section_key(sec, key) and ProjectSettings.has_setting(full):
				ProjectSettings.set_setting(full, null)
				any = true
	if any:
		# Without this, Godot asks about "files newer on disk" at the next click.
		ProjectSettings.save()
		_project = FileAccess.get_file_as_string("res://project.godot")
		_saved.erase("res://project.godot")


func _say(text: String) -> void:
	push_warning("jam: " + text)
	if EditorInterface.has_method("get_editor_toaster"):
		EditorInterface.call("get_editor_toaster").call("push_toast", text, 1)
