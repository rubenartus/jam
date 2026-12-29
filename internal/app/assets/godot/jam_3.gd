@tool
extends EditorPlugin
## Tells the jam program on this computer what is open and unsaved, and takes in
## files that others changed. Without jam running it does nothing. Nothing is
## sent anywhere else, and nothing of it gets into an exported game.
##
## This file is never changed once it is out. A newer plugin gets a new file
## name, because replacing a script under a running editor can crash it.
## Needs Godot 4.3. What only newer versions have is called by name.

const PLUGIN: int = 3
const FOLDER: String = "res://addons/jam/"
const TURNED_OFF: String = "res://addons/jam/turned_off.txt"
const SCENES: Array[String] = ["tscn", "scn"]
const RESOURCES: Array[String] = ["tres", "res", "gdshader", "gdshaderinc", "material", "theme"]
const SHADERS: Array[String] = ["gdshader", "gdshaderinc"]
const TEXTS: Array[String] = ["gd", "cs", "json", "txt", "md", "cfg", "ini", "log", "csv", "xml", "yml", "yaml", "toml"]
const TIMEOUT: int = 4000 # ms
const MOST: int = 8 << 20 # bytes in an answer
const MOST_SAVED: int = 500
const PATIENCE: int = 30000 # ms to wait for a mouse button that seems to be held
const TYPING: int = 5000

enum Step { REST, CONNECT, PROVE, REPORT }

var _timer: Timer
var _export: EditorExportPlugin
var _net: HTTPClient = HTTPClient.new()
var _step: Step = Step.REST
var _asked: bool = false # a question is on its way
var _proven: bool = false # jam is at the other end of this connection
var _nonce: String = ""
var _answer: PackedByteArray = PackedByteArray()
var _end: int = 0 # when to give up
var _again: bool = false
var _working: bool = false
var _since: int = 0
var _edited: int = 0
var _started: int = 0
var _address: String = "" # what jam's address file says
var _port: int = 0
var _token: String = ""
var _config: String = "" # jam's settings for this project
var _silent: int = 0 # seconds without an answer
var _heard: bool = false
var _todo: Dictionary = {} # files to take in: path -> number jam gave the change
var _due: Dictionary = {} # open scenes to load again
var _spread: Dictionary = {} # changed scenes whose users are in _due already
var _acks: Dictionary = {} # taken in, to be reported
var _sent: Dictionary = {}
var _told: Dictionary = {} # what the human has been told already: path -> text
var _broken: Dictionary = {} # scenes that cannot be loaded: path -> checksum
var _news: Dictionary = {} # everything jam has named so far
var _scan: bool = false # a look at the file system is due
var _project: String = ""
var _settings_sum: String = ""
var _first_look: int = 1 # seconds until the file is compared with Godot's memory
var _saved: Dictionary = {} # what this editor wrote last: path -> checksum
var _files: PackedStringArray = PackedStringArray() # materials, shaders and so on
var _tools: PackedStringArray = PackedStringArray() # all scripts
var _list: bool = true # both are out of date
var _touched: Dictionary = {} # those of _files that are not saved
var _same_since: Dictionary = {} # shaders that have taken in their file: path -> since when
var _code: Dictionary = {} # shaders as they were when last the same as their file
var _running: Dictionary = {} # those that run in the editor
var _off: bool = false
var _waiting: int = 0 # since when a busy hand is waited for
var _typed: String = ""
var _typed_at: int = 0
var _dirty: Dictionary = {} # before Godot 4.7: scenes changed since they were saved
var _clean: Dictionary = {} # before Godot 4.7: path -> [history, its version when saved]


func _enter_tree() -> void:
	_export = JamLeavesItselfOut.new()
	add_export_plugin(_export)
	_started = _now()
	_timer = Timer.new()
	_timer.wait_time = 1.0
	_timer.autostart = true
	_connect(_timer.timeout, _tick)
	add_child(_timer)
	_connect(scene_saved, _on_saved)
	_connect(scene_closed, _on_closed)
	_connect(scene_changed, _on_shown)
	_connect(resource_saved, _on_resource_saved)
	_connect(project_settings_changed, _on_settings_saved)
	_connect(get_undo_redo().history_changed, _on_edited)
	_connect(EditorInterface.get_resource_filesystem().filesystem_changed, _on_files_changed)


func _exit_tree() -> void:
	if not _off and _step == Step.REST and _proven:
		_ask(Step.REPORT, "/api/editor", JSON.stringify({ # goodbye: nothing is unsaved any more
			"root": ProjectSettings.globalize_path("res://"),
			"edited": _edited,
			"since": _since,
			"pid": OS.get_process_id(),
			"started": _started,
			"plugin": PLUGIN,
			"saved": _saved,
		}), true)
	_hang_up()
	remove_export_plugin(_export)
	_disconnect(get_undo_redo().history_changed, _on_edited)
	_disconnect(EditorInterface.get_resource_filesystem().filesystem_changed, _on_files_changed)


## The human turned the plugin off. jam respects that while this file is there.
func _disable_plugin() -> void:
	_off = true
	var f: FileAccess = FileAccess.open(TURNED_OFF, FileAccess.WRITE)
	if f:
		var _ok: Variant = f.call("store_string", "Somebody turned off jam's plugin in Godot, so jam does not turn it on again.\nWithout it, unsaved work in Godot is not protected.\nTo have it back: jam setup godot\n")


func _enable_plugin() -> void:
	_first_look = 5
	if FileAccess.file_exists(TURNED_OFF):
		var _err: Error = DirAccess.remove_absolute(TURNED_OFF)


func _connect(s: Signal, c: Callable) -> void:
	if not s.is_connected(c):
		var _err: int = s.connect(c)


func _disconnect(s: Signal, c: Callable) -> void:
	if s.is_connected(c):
		s.disconnect(c)


func _now() -> int:
	return int(Time.get_unix_time_from_system() * 1000.0)


func _text(path: String) -> String:
	return FileAccess.get_file_as_string(path) if FileAccess.file_exists(path) else ""


# ---- What the human does


func _on_saved(path: String) -> void:
	_note_clean(path)
	_note_saved(path)
	_report.call_deferred()


func _note_saved(path: String) -> void:
	if not path.begins_with("res://") or not FileAccess.file_exists(path):
		return
	var _was: bool = _saved.erase(path) # so that the newest is last
	_saved[path] = FileAccess.get_md5(path)
	if _saved.size() > MOST_SAVED:
		_was = _saved.erase(_saved.keys()[0])


func _on_resource_saved(res: Resource) -> void:
	_on_saved(res.resource_path)


func _on_settings_saved() -> void:
	_look_at_settings()
	_report.call_deferred()


## Godot often writes its settings later than it says so. When the file has the
## same values as Godot's memory, this editor wrote it, or need not hear of it.
func _look_at_settings() -> void:
	var path: String = "res://project.godot"
	if _first_look > 0 or _todo.has(path):
		return
	var sum: String = FileAccess.get_md5(path) if FileAccess.file_exists(path) else ""
	if sum == "" or sum == _settings_sum:
		return
	var first: bool = _settings_sum == ""
	_settings_sum = sum
	var text: String = _text(path)
	if _knows_settings(text):
		_project = text
		if not first:
			_note_saved(path)
	elif first: # changed after Godot had read it and before this plugin began
		_settings()


func _knows_settings(text: String) -> bool:
	var file: ConfigFile = ConfigFile.new()
	if file.parse(text) != OK:
		return false
	for sec: String in file.get_sections():
		for key: String in file.get_section_keys(sec):
			var full: String = key if sec == "" else sec + "/" + key
			if full != "config_version" and not _same(ProjectSettings.get_setting(full), file.get_value(sec, key)):
				return false
	return true


func _on_closed(path: String) -> void:
	_forget(path)
	_report.call_deferred()


func _on_files_changed() -> void:
	_list = true


func _on_edited() -> void:
	var root: Node = EditorInterface.get_edited_scene_root()
	var fresh: bool = root and root.scene_file_path != "" and not _dirty.has(root.scene_file_path)
	if fresh:
		_dirty[root.scene_file_path] = true
	if fresh or _now() - _edited > 300:
		_report.call_deferred() # at once: jam must not write under an edit
	_edited = _now()


## Before Godot 4.7: remembers the place in the undo history where the scene is
## the same as its file.
func _on_shown(root: Node) -> void:
	if root and root.scene_file_path != "" and not _clean.has(root.scene_file_path):
		_note_history(root)


func _note_history(root: Node) -> void:
	var id: int = get_undo_redo().get_object_history_id(root)
	_clean[root.scene_file_path] = [id, _version(id)]


func _version(id: int) -> int:
	var h: UndoRedo = get_undo_redo().get_history_undo_redo(id)
	return h.get_version() if h else -1


func _note_clean(path: String) -> void:
	var _was: bool = _dirty.erase(path)
	var root: Node = EditorInterface.get_edited_scene_root()
	if root and root.scene_file_path == path:
		_note_history(root)
	elif _clean.has(path):
		var c: Array = _clean[path]
		c[1] = _version(_number(c[0]))


func _forget(path: String) -> void:
	var _was: bool = _dirty.erase(path)
	_was = _clean.erase(path)
	_was = _due.erase(path)


func _unsaved() -> PackedStringArray:
	var all: Dictionary = {}
	if EditorInterface.has_method("get_unsaved_scenes"):
		for p: String in EditorInterface.call("get_unsaved_scenes"):
			all[p] = true
	else:
		var tabs: PackedStringArray = EditorInterface.get_open_scenes()
		for p: String in _dirty:
			var c: Array = _clean.get(p, [])
			if p in tabs and (c.is_empty() or _version(_number(c[0])) != _number(c[1])):
				all[p] = true
	var se: ScriptEditor = EditorInterface.get_script_editor()
	if se and se.has_method("get_unsaved_files"):
		for p: String in se.call("get_unsaved_files"):
			all[p] = true
	elif se:
		var shown: Dictionary = _script_tabs()
		for p: String in shown:
			var e: CodeEdit = shown[p]
			if e.get_version() != e.get_saved_version():
				all[p] = true
	for p: String in _files:
		if _is_edited(p):
			all[p] = true
			_touched[p] = true
		elif _touched.erase(p): # saved together with a scene, which nothing announces
			_note_saved(p)
	var out: PackedStringArray = PackedStringArray()
	for p: String in all:
		p = p.get_slice("::", 0) # a script inside of a scene
		if p.begins_with("res://") and not p in out:
			var _full: bool = out.append(p)
	return out


## Whether a material, shader or other resource was changed and not saved, no
## matter where in the editor.
func _is_edited(path: String) -> bool:
	if not ResourceLoader.has_cached(path) or not EditorInterface.has_method("is_object_edited"):
		return false
	var res: Resource = ResourceLoader.load(path)
	if not res or not EditorInterface.call("is_object_edited", res):
		return false
	if res is Shader or res is ShaderInclude: # Godot marks them when they are only opened
		var code: String = str(res.get("code"))
		if code.replace("\r\n", "\n") == _text(path).replace("\r\n", "\n"):
			_code[path] = code
		return _code.get(path) != code
	return true


func _is_running(path: String) -> bool:
	if not ResourceLoader.has_cached(path):
		return false
	var s: Script = ResourceLoader.load(path) as Script
	return s and s.is_tool()


func _list_files() -> void:
	_list = false
	_files.clear()
	_tools.clear()
	var dirs: Array[EditorFileSystemDirectory] = [EditorInterface.get_resource_filesystem().get_filesystem()]
	while not dirs.is_empty():
		var d: EditorFileSystemDirectory = dirs.pop_back()
		if not d:
			continue
		for i: int in d.get_subdir_count():
			dirs.append(d.get_subdir(i))
		for i: int in d.get_file_count():
			var ext: String = d.get_file(i).get_extension()
			if ext in RESOURCES:
				var _full: bool = _files.append(d.get_file_path(i))
			elif ext == "gd" and not d.get_file_path(i).begins_with(FOLDER):
				var _full: bool = _tools.append(d.get_file_path(i))


## Before Godot 4.7: the open scripts and where their text is shown. Only when
## text files are open too, the two lists do not match and nothing can be said.
func _script_tabs() -> Dictionary:
	var out: Dictionary = {}
	var se: ScriptEditor = EditorInterface.get_script_editor()
	var editors: Array[ScriptEditorBase] = se.get_open_script_editors()
	var scripts: Array[Script] = se.get_open_scripts()
	for i: int in editors.size():
		var path: String = str(editors[i].get_meta("_edit_res_path", ""))
		if path == "" and scripts.size() == editors.size():
			path = scripts[i].resource_path
		var base: CodeEdit = editors[i].get_base_editor() as CodeEdit
		if base and path.begins_with("res://"):
			out[path] = base
	return out


# ---- Talking to jam


func _find_jam() -> bool:
	# jam writes its address next to the git data, somewhere above the project.
	var dir: String = ProjectSettings.globalize_path("res://").trim_suffix("/")
	for i: int in 6:
		var git: String = dir.path_join(".git")
		if FileAccess.file_exists(git): # a git worktree: the file points to the real place
			var line: String = _text(git).strip_edges()
			if line.begins_with("gitdir: "):
				git = line.substr(8)
				if git.is_relative_path():
					git = dir.path_join(git)
		if FileAccess.file_exists(git.path_join("jam/config.json")):
			_config = git.path_join("jam/config.json")
		var f: String = git.path_join("jam/daemon.json")
		if FileAccess.file_exists(f):
			var text: String = _text(f)
			if text == _address:
				return _port > 0
			_hang_up() # another jam, or the same one started again
			_address = text
			var d: Dictionary = _parse(text)
			_port = _number(d.get("port"))
			_token = str(d.get("token", ""))
			if _port > 65535 or _token == "" or not _token.is_valid_filename():
				_port = 0
			return _port > 0
		var up: String = dir.get_base_dir()
		if up == dir:
			break
		dir = up
	return false


func _parse(text: String) -> Dictionary:
	var json: JSON = JSON.new() # JSON.parse_string would complain in the output panel
	if json.parse(text) == OK and json.data is Dictionary:
		return json.data
	return {}


func _number(v: Variant) -> int:
	if v is int:
		var i: int = v
		return i
	if v is float: # all numbers from JSON
		var f: float = v
		return int(f)
	return 0


func _tick() -> void:
	_first_look = maxi(_first_look - 1, 0) # after it was turned on, Godot may still have to save
	_take_in()
	_look_at_settings()
	_report()
	_silent += 1
	if _silent > (60 if _heard else 20) and not _told.has("jam"):
		_say_it_is_off()


## Once, and not when jam was stopped on purpose or was never used here.
func _say_it_is_off() -> void:
	if _config == "" or not FileAccess.file_exists(_config):
		return
	var auto: Variant = _parse(_text(_config)).get("auto")
	if not auto is bool or not auto:
		return
	var text: String = "jam is not running, so nothing is shared. Start it: open a terminal in this folder and run: jam"
	_told["jam"] = text
	print(text)
	_toast(text)


func _report() -> void:
	if _step != Step.REST:
		_again = true
		return
	if not is_inside_tree() or not _find_jam():
		return
	_again = false
	_end = Time.get_ticks_msec() + TIMEOUT
	if _proven and _net.get_status() == HTTPClient.STATUS_CONNECTED:
		_send_report()
	else:
		_hang_up()
		if _net.connect_to_host("127.0.0.1", _port) == OK:
			_step = Step.CONNECT
	set_process(_step != Step.REST)


func _process(_delta: float) -> void:
	if _step == Step.REST:
		set_process(false)
		return
	var _err: Error = _net.poll()
	var status: HTTPClient.Status = _net.get_status()
	if status == HTTPClient.STATUS_BODY:
		_answer.append_array(_net.read_response_body_chunk())
		status = _net.get_status()
	if Time.get_ticks_msec() > _end or _answer.size() > MOST:
		_hang_up() # the next report asks for the same again
	elif status == HTTPClient.STATUS_CONNECTED:
		if _asked:
			_asked = false
			_answered()
		else:
			# The port may belong to somebody else since jam crashed. Only jam
			# can answer this, and it gets the token on this connection only.
			_nonce = '"' + Crypto.new().generate_random_bytes(16).hex_encode() + '"'
			_ask(Step.PROVE, "/api/proof", _nonce, false)
	elif status in [HTTPClient.STATUS_DISCONNECTED, HTTPClient.STATUS_CANT_CONNECT, HTTPClient.STATUS_CONNECTION_ERROR, HTTPClient.STATUS_CANT_RESOLVE, HTTPClient.STATUS_TLS_HANDSHAKE_ERROR]:
		_hang_up()


func _hang_up() -> void:
	_net.close()
	_step = Step.REST
	_asked = false
	_proven = false


func _ask(step: Step, path: String, body: String, with_token: bool) -> void:
	_step = step
	_answer.clear()
	var headers: PackedStringArray = PackedStringArray(["Content-Type: application/json"])
	if with_token:
		var _full: bool = headers.append("X-Jam-Token: " + _token)
	_asked = _net.request(HTTPClient.METHOD_POST, path, headers, body) == OK
	if not _asked:
		_hang_up()


func _answered() -> void:
	var good: bool = _net.get_response_code() == 200
	if _step == Step.PROVE:
		var proof: String = Crypto.new().hmac_digest(HashingContext.HASH_SHA256, _token.to_utf8_buffer(), ("jam proof\n" + _nonce).to_utf8_buffer()).hex_encode()
		if good and _answer.get_string_from_ascii().strip_edges() == '"' + proof + '"':
			_proven = true
			_send_report()
		else:
			_hang_up()
		return
	_step = Step.REST
	if good:
		_on_reply(_answer)
	else:
		_hang_up()


func _send_report() -> void:
	if _list and not EditorInterface.get_resource_filesystem().is_scanning():
		_list_files()
	var root: Node = EditorInterface.get_edited_scene_root()
	var selected: PackedStringArray = PackedStringArray()
	if root:
		for n: Node in EditorInterface.get_selection().get_selected_nodes():
			if selected.size() >= 8:
				break
			var _full: bool = false
			if n == root:
				_full = selected.append(str(n.name))
			elif root.is_ancestor_of(n):
				_full = selected.append(str(root.get_path_to(n)))
	var front: Script = EditorInterface.get_script_editor().get_current_script()
	# Godot crashes when a script that runs inside of the editor gets new
	# variables. So jam has to keep those files as they are until it is closed.
	_running.clear()
	for p: String in _tools:
		if _is_running(p):
			_running[p] = true
	_sent = _acks.duplicate()
	var body: String = JSON.stringify({
		"root": ProjectSettings.globalize_path("res://"),
		"scene": root.scene_file_path if root else "",
		"script": front.resource_path if front and not "::" in front.resource_path else "",
		"selected": selected,
		"unsaved": _unsaved(),
		"saved": _saved,
		"running": _running.keys(),
		"edited": _edited,
		"since": _since,
		"pid": OS.get_process_id(),
		"started": _started,
		"plugin": PLUGIN,
		"godot": str(Engine.get_version_info().get("string", "")),
		"acks": _sent,
	})
	_ask(Step.REPORT, "/api/editor", body, true)


func _on_reply(body: PackedByteArray) -> void:
	if body.is_empty() or body[0] != 123: # {
		return
	var d: Dictionary = _parse(body.get_string_from_utf8())
	var next: int = _number(d.get("next"))
	if next <= 0 or not d.get("changed") is Array:
		return
	_since = next
	_silent = 0
	_heard = true
	for p: String in _sent:
		if _acks.get(p, 0) == _sent[p]:
			var _was: bool = _acks.erase(p)
	var gens: Dictionary = {}
	if d.get("gens") is Dictionary:
		gens = d["gens"]
	var changed: Array = d["changed"]
	for x: Variant in changed:
		var p: String = str(x)
		if p.begins_with("res://"):
			_todo[p] = maxi(_number(_todo.get(p, 0)), _number(gens.get(p, 0)))
			_news[p] = true
			var _was: bool = _spread.erase(p)
			_scan = true
	if d.get("waiting") is Array:
		for x: Variant in d["waiting"]:
			if _running.has(str(x)):
				_tell(str(x), "Somebody changed %s, which runs inside of your editor. Restart Godot to get the new version." % str(x))
	if not changed.is_empty():
		_take_in()
	if _again:
		_report()


# ---- Taking in what others changed


func _take_in() -> void:
	if _todo.is_empty() and _due.is_empty():
		_waiting = 0
		return
	if _working or not is_inside_tree():
		return # Godot can call timers in the middle of loading a scene
	_working = true
	_take_in_now()
	_working = false


## In the order Godot needs: first it notices the files and imports them, then
## resources and scripts, then the scenes that use them, the one in front last.
func _take_in_now() -> void:
	var fs: EditorFileSystem = EditorInterface.get_resource_filesystem()
	if fs.is_scanning():
		return
	if Input.get_mouse_button_mask() != 0 and _wait():
		return # something is being dragged
	if _scan:
		_scan = false
		fs.scan_sources()
		_connect(get_tree().create_timer(0.15).timeout, _take_in)
		return
	if fs.has_method("is_importing") and fs.call("is_importing"):
		return
	var unsaved: PackedStringArray = _unsaved()
	var tabs: PackedStringArray = EditorInterface.get_open_scenes()
	var scenes: Dictionary = {} # changed ones
	var scripts: bool = false
	for p: String in _todo.keys():
		var ext: String = p.get_extension().to_lower()
		if ext in SCENES and p in tabs and not FileAccess.file_exists(p):
			_tell(p, "%s was deleted or moved by somebody else. Close its tab; saving would bring it back." % p)
			continue
		if p in unsaved:
			continue # jam combines both versions when this is saved
		if ext in SCENES:
			if not _spread.has(p):
				_spread[p] = true
				scenes[p] = true
			if not p in tabs:
				if ResourceLoader.has_cached(p) and FileAccess.file_exists(p):
					var _res: Resource = ResourceLoader.load(p, "", ResourceLoader.CACHE_MODE_REPLACE)
				_done(p)
			else:
				_due[p] = true
		elif p == "res://project.godot":
			_settings()
			_done(p)
		elif not FileAccess.file_exists(p):
			_done(p)
		elif ext in SHADERS:
			_shader(p)
		elif ext in RESOURCES:
			if ResourceLoader.has_cached(p):
				var _res: Resource = ResourceLoader.load(p, "", ResourceLoader.CACHE_MODE_REPLACE)
			_done(p)
		elif ext in TEXTS:
			scripts = true
		else:
			_done(p)
	if scripts:
		_scripts(unsaved)
	# Open scenes that contain a changed scene show the old one otherwise.
	if not scenes.is_empty():
		var known: Dictionary = {}
		for s: String in tabs:
			if not s in unsaved and _uses(s, scenes, known):
				_due[s] = true
	_scenes(unsaved, tabs)
	_close_question()
	if not _acks.is_empty():
		_report()


## An open shader tab writes its own text back into the shader, so it needs the
## new text too. jam hears of it only when both have been the same for a while.
func _shader(path: String) -> void:
	if not ResourceLoader.has_cached(path):
		_done(path)
		return
	var text: String = _text(path).replace("\r\n", "\n")
	var old: String = str(ResourceLoader.load(path).get("code")).replace("\r\n", "\n")
	if old == text:
		var since: int = _number(_same_since.get(path, 0))
		if since == 0:
			_same_since[path] = Time.get_ticks_msec()
		elif Time.get_ticks_msec() - since > 1500:
			var _was: bool = _same_since.erase(path)
			_done(path)
		return
	var _gone: bool = _same_since.erase(path)
	var tabs: Array[CodeEdit] = []
	var scripts: ScriptEditor = EditorInterface.get_script_editor()
	for n: Node in get_tree().root.find_children("*", "CodeEdit", true, false):
		var e: CodeEdit = n as CodeEdit
		if e and e.text == old and not scripts.is_ancestor_of(e):
			tabs.append(e)
	var _res: Resource = ResourceLoader.load(path, "", ResourceLoader.CACHE_MODE_REPLACE)
	for e: CodeEdit in tabs:
		_show(e, text)


func _show(e: CodeEdit, text: String) -> void:
	var column: int = e.get_caret_column()
	var line: int = e.get_caret_line()
	var top: float = e.scroll_vertical
	e.text = text
	e.tag_saved_version()
	e.set_caret_line(mini(line, e.get_line_count() - 1))
	e.set_caret_column(column)
	e.scroll_vertical = top


func _uses(scene: String, changed: Dictionary, known: Dictionary) -> bool:
	if known.has(scene):
		return known[scene]
	known[scene] = false
	if not FileAccess.file_exists(scene) or _broken.has(scene):
		return false
	for dep: String in ResourceLoader.get_dependencies(scene):
		var path: String = dep.get_slice("::", 2) if "::" in dep else dep
		if path.get_extension() in SCENES and (changed.has(path) or _uses(path, changed, known)):
			known[scene] = true
			break
	return known[scene]


func _scenes(unsaved: PackedStringArray, tabs: PackedStringArray) -> void:
	var list: PackedStringArray = PackedStringArray()
	for s: String in _due.keys():
		if not s in tabs or not FileAccess.file_exists(s):
			var _was: bool = _due.erase(s)
		elif s in unsaved:
			if not _todo.has(s): # only something inside of it changed
				var _was: bool = _due.erase(s)
		elif _todo.has(s) and _saved.get(s, "") == FileAccess.get_md5(s):
			_done(s) # what is there is our own; reloading would only cost the undo history
			var _was: bool = _due.erase(s)
		else:
			var _full: bool = list.append(s)
	if list.is_empty() or _hands_busy():
		return # jam knows that this waits, so nothing can be lost
	_waiting = 0
	var front: String = ""
	var root: Node = EditorInterface.get_edited_scene_root()
	if root:
		front = root.scene_file_path
	if front in list:
		list.remove_at(list.find(front))
		var _full: bool = list.append(front)
	for s: String in list:
		if not _is_whole(s):
			continue
		EditorInterface.reload_scene_from_path(s)
		var _was: bool = _due.erase(s)
		_note_clean(s)
		_done(s)


## Whether the new version of a scene can be loaded. If not, Godot would close
## its tab and show an alert, so the old one stays until the file is whole.
func _is_whole(path: String) -> bool:
	var sum: String = FileAccess.get_md5(path)
	if _broken.get(path, "") == sum:
		return false
	for dep: String in ResourceLoader.get_dependencies(path):
		var file: String = dep.get_slice("::", 2) if "::" in dep else dep
		if not ResourceLoader.exists(file) and not ResourceLoader.exists(dep.get_slice("::", 0)):
			_tell(path, "The new version of %s from somebody else needs %s, which is missing. Your tab shows the old version." % [path, file])
			return false
	if ResourceLoader.load(path, "", ResourceLoader.CACHE_MODE_IGNORE) is PackedScene:
		return true
	_broken[path] = sum
	_tell(path, "The new version of %s from somebody else is broken. Your tab shows the old version." % path)
	return false


## Whether loading a scene now would pull something out of the human's hands: a
## drag, an open menu or dialog, a value that is being typed.
func _hands_busy() -> bool:
	if Input.get_mouse_button_mask() != 0 and _wait():
		return true
	for n: Node in get_tree().root.find_children("*", "Window", true, false):
		var w: Window = n as Window
		if w and w.visible and (w.popup_window or w.exclusive) and not _asks_about_disk(w):
			return true
	var focus: Control = get_viewport().gui_get_focus_owner()
	if focus is LineEdit or focus is TextEdit and not focus is CodeEdit:
		var now: String = str(focus.get_instance_id()) + str(focus.get("text"))
		if now != _typed:
			_typed = now
			_typed_at = Time.get_ticks_msec()
		return Time.get_ticks_msec() - _typed_at < TYPING
	return false


## Godot asks what to do about "files modified outside" when its window gets the
## focus before jam's change was taken in. Then the question is answered here:
## a clean scene was loaded again, an unsaved one is combined when it is saved.
func _close_question() -> void:
	for n: Node in get_tree().root.find_children("*", "ConfirmationDialog", true, false):
		var w: ConfirmationDialog = n as ConfirmationDialog
		if w and w.visible and _asks_about_disk(w):
			for t: Node in w.find_children("*", "Tree", true, false):
				var tree: Tree = t as Tree
				var item: TreeItem = tree.get_root().get_first_child() if tree.get_root() else null
				while item:
					if not _is_news(item.get_text(0)):
						return
					item = item.get_next()
			w.hide()


func _asks_about_disk(w: Window) -> bool:
	if w is ConfirmationDialog:
		for c: Dictionary in w.get_signal_connection_list("confirmed"):
			var f: Callable = c["callable"]
			if "_reload_modified" in str(f):
				return true
	return false


func _is_news(file: String) -> bool:
	for p: String in _news:
		if p == file or p.ends_with("/" + file):
			return true
	return false


func _wait() -> bool:
	if _waiting == 0:
		_waiting = Time.get_ticks_msec()
	return Time.get_ticks_msec() - _waiting < PATIENCE


func _done(p: String) -> void:
	# If this editor has written the file since, it did so without knowing the
	# new version. Then jam must not hear that it was taken in: it combines both.
	var mine: bool = _saved.has(p) and FileAccess.file_exists(p) and FileAccess.get_md5(p) == _saved[p]
	if _number(_todo.get(p, 0)) > 0 and not mine:
		_acks[p] = _todo[p]
	var _was: bool = _todo.erase(p)
	_was = _told.erase(p)
	_was = _broken.erase(p)
	_was = _spread.erase(p)


func _scripts(unsaved: PackedStringArray) -> void:
	var se: ScriptEditor = EditorInterface.get_script_editor()
	var able: bool = se.has_method("reload_open_files")
	if able:
		var _nothing: Variant = se.call("reload_open_files")
	var shown: Dictionary = _script_tabs()
	for p: String in _todo.keys():
		if p in unsaved or not p.get_extension().to_lower() in TEXTS or not FileAccess.file_exists(p):
			continue
		var text: String = _text(p)
		var e: CodeEdit = shown.get(p)
		if not e and not able and shown.size() < se.get_open_script_editors().size():
			_todo[p] = 0 # an open tab may show the old text, so jam must not hear that it is taken in
		if e and e.text != text.replace("\r\n", "\n"):
			if able:
				continue # not yet; next time
			_show(e, text)
		if p.get_extension() == "gd" and not p.begins_with(FOLDER) and ResourceLoader.has_cached(p):
			var s: GDScript = ResourceLoader.load(p) as GDScript
			if s and s.source_code != text:
				if s.is_tool(): # it may be running in this editor: replacing it can crash Godot
					_tell("tool", "Others changed scripts that run inside of the editor, such as %s. Save everything and restart Godot to use the new version." % p)
				else:
					s.source_code = text
					var _err: Error = s.reload(true)
		_done(p)


## Godot keeps the project settings in memory and writes all of them when one is
## changed, so new ones have to get into its memory too.
func _settings() -> void:
	var before: ConfigFile = ConfigFile.new()
	var now: ConfigFile = ConfigFile.new()
	var text: String = _text("res://project.godot")
	if text == _project or text == "" or now.parse(text) != OK:
		return
	var _err: Error = before.parse(_project)
	_project = text
	var any: bool = false
	for sec: String in now.get_sections():
		for key: String in now.get_section_keys(sec):
			var value: Variant = now.get_value(sec, key)
			var full: String = key if sec == "" else sec + "/" + key
			if full == "config_version":
				continue # not a setting: Godot writes it by itself
			if before.has_section_key(sec, key) and _same(before.get_value(sec, key), value):
				continue
			if not ProjectSettings.has_setting(full) or not _same(ProjectSettings.get_setting(full), value):
				ProjectSettings.set_setting(full, value)
				any = true
	for sec: String in before.get_sections():
		for key: String in before.get_section_keys(sec):
			var full: String = key if sec == "" else sec + "/" + key
			if not now.has_section_key(sec, key) and ProjectSettings.has_setting(full):
				ProjectSettings.set_setting(full, null)
				any = true
	if any:
		# Without this, Godot asks about "files newer on disk" at the next click.
		_err = ProjectSettings.save()
		_project = _text("res://project.godot")
		var _was: bool = _saved.erase("res://project.godot")


func _same(a: Variant, b: Variant) -> bool:
	return var_to_str(a) == var_to_str(b) # two objects are never equal


func _tell(path: String, text: String) -> void:
	if _told.get(path, "") == text:
		return
	_told[path] = text
	push_warning("jam: " + text)
	_toast(text)


func _toast(text: String) -> void:
	if EditorInterface.has_method("get_editor_toaster"):
		var toaster: Object = EditorInterface.call("get_editor_toaster")
		var _nothing: Variant = toaster.call("push_toast", text, 1)


## Keeps this plugin out of exported games.
class JamLeavesItselfOut extends EditorExportPlugin:
	func _get_name() -> String:
		return "!jam" # in this order: Godot's own exporter would take the script first

	func _export_file(path: String, _type: String, _features: PackedStringArray) -> void:
		if path.begins_with(FOLDER):
			skip()
