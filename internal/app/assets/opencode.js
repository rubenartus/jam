// Connects OpenCode to jam. Written by "jam setup opencode", replaced by newer
// versions of jam. It only fits this computer, so it is not shared.
//
// One file for OpenCode 1 (server) and OpenCode 2 (setup). Whatever goes
// wrong here must never get in the agent's way: silence means "carry on".
import { spawn, spawnSync } from "node:child_process"

const JAM = "__JAM__"
const PATIENCE = 12000 // ms; a report that takes longer than this is given up
const AUTO = "[jam, automatic: not typed by your human]"

// OpenCode's names for tools and their inputs, in the words jam knows.
function translate(tool, a) {
  a = a && typeof a === "object" ? a : {}
  const file = a.filePath ?? a.file_path ?? a.path
  switch (tool) {
    case "edit":
    case "multiedit":
      return ["Edit", { file_path: file }]
    case "write":
      return ["Write", { file_path: file }]
    case "patch":
    case "apply_patch":
      return ["apply_patch", { command: a.patchText ?? a.patch ?? a.input ?? "" }]
    case "bash":
    case "shell":
      return ["Bash", { command: a.command ?? "" }]
  }
  return [tool, {}]
}

function bridge({ dir, parentOf, send, forget }) {
  const sessions = new Map()
  const busy = new Set()
  let closed = false
  let hung = 0 // when jam last took too long
  const roots = new Map()

  const state = (id) => {
    if (!sessions.has(id)) sessions.set(id, { briefed: false, again: false, stopped: false, info: [], waiter: null })
    return sessions.get(id)
  }

  // A subagent works for the session that started it.
  async function root(id) {
    if (roots.has(id)) return roots.get(id)
    let top = id
    for (let i = 0; i < 10; i++) {
      let up
      try {
        up = await parentOf(top)
      } catch {
        return id // not known right now; ask again next time
      }
      if (!up) break
      top = up
    }
    roots.set(id, top)
    return top
  }

  const input = (event, id, more) => JSON.stringify({ hook_event_name: event, session_id: id, cwd: dir, ...more })

  function start(what, text) {
    if (closed) return { p: null, done: Promise.resolve({ code: 0, out: "", err: "" }) }
    const p = spawn(JAM, ["hook", "opencode", what], { cwd: dir, stdio: ["pipe", "pipe", "pipe"] })
    busy.add(p)
    p.on("close", () => busy.delete(p))
    const done = new Promise((resolve) => {
      let out = "", err = ""
      if (what === "event") {
        const t = setTimeout(() => (p.kill("SIGKILL"), (hung = Date.now()), resolve({ code: 0, out: "", err: "" })), PATIENCE)
        p.on("close", () => clearTimeout(t))
      }
      p.stdout.on("data", (d) => (out += d))
      p.stderr.on("data", (d) => (err += d))
      p.stdin.on("error", () => {})
      p.on("error", () => resolve({ code: 0, out: "", err: "" }))
      p.on("close", (code) => resolve({ code, out, err }))
    })
    p.stdin.end(text)
    return { p, done }
  }

  async function tell(event, id, more) {
    // One step may wait for a jam that hangs, not each one.
    if (Date.now() - hung < 30000 && event.endsWith("ToolUse")) return { text: "", deny: "", more: "" }
    try {
      const r = await start("event", input(event, id, more)).done
      const o = r.out.trim() ? JSON.parse(r.out) : {}
      const h = o.hookSpecificOutput ?? {}
      return {
        text: h.additionalContext ?? "",
        deny: h.permissionDecision === "deny" ? h.permissionDecisionReason : "",
        more: o.decision === "block" ? o.reason : "",
      }
    } catch {
      return { text: "", deny: "", more: "" }
    }
  }

  function quiet(s) {
    const w = s.waiter
    s.waiter = null
    clearTimeout(s.timer)
    if (w) w.kill()
  }

  async function brief(id, s) {
    if (s.briefed) return ""
    s.briefed = true
    return (await tell("SessionStart", id, { source: "startup" })).text
  }

  const join = (...t) => t.filter(Boolean).join("\n\n")

  // Starts a turn that the human did not ask for, and says so.
  async function wake(id, text) {
    const s = state(id)
    quiet(s)
    const n = await tell("UserPromptSubmit", id, { prompt: AUTO })
    await send(id, join(AUTO, text, text.startsWith("[jam] News") ? n.text.replace(/^\[jam\] News[^\n]*\n+/, "") : n.text))
  }

  // The agent rests, but without being woken by news.
  function rest(id) {
    if (!closed) spawn(JAM, ["idle", "--as", "opencode:" + id], { cwd: dir, stdio: "ignore" }).on("error", () => {})
  }

  const api = {
    root,
    // The human wrote something. Returns what the agent should know with it.
    async prompt(sid) {
      const id = await root(sid)
      if (id !== sid) return ""
      const s = state(id)
      quiet(s)
      s.stopped = s.again = false
      return join(await brief(id, s), (await tell("UserPromptSubmit", id, { prompt: "" })).text)
    },
    // Throws when the agent should think again first.
    async before(sid, tool, args) {
      const [name, a] = translate(tool, args)
      if (!["Edit", "Write", "apply_patch", "Bash"].includes(name)) return
      const id = await root(sid)
      const r = await tell("PreToolUse", id, { tool_name: name, tool_input: a })
      if (r.deny) throw new Error(r.deny)
      if (r.text) state(id).info.push(r.text)
    },
    async after(sid, tool, args) {
      const [name, a] = translate(tool, args)
      const id = await root(sid)
      const s = state(id)
      const info = s.info.splice(0)
      const r = await tell("PostToolUse", id, { tool_name: name, tool_input: a, subagent: sid !== id || s.stopped })
      // A stopped tool still reports back, after the stop.
      if (s.stopped) rest(id)
      return join(...info, sid === id && (await brief(id, s)), r.text)
    },
    // The human pressed stop: do not start again by ourselves.
    async interrupted(sid) {
      const id = await root(sid)
      if (id !== sid) return
      state(id).stopped = true
      rest(id)
    },
    async compacted(sid) {
      if ((await root(sid)) === sid) state(sid).briefed = false
    },
    async idle(sid) {
      const id = await root(sid)
      const s = sessions.get(id)
      // After a stop, news is left alone until the human writes again.
      if (id !== sid || !s) return
      if (s.stopped) return rest(id)
      quiet(s)
      const turn = (s.turn = {})
      const r = await tell("Stop", id, { stop_hook_active: s.again })
      if (s.stopped || s.turn !== turn) return
      s.again = !!r.more
      if (r.more) return send(id, join(AUTO, r.more))
      const w = start("wake", input("Stop", id))
      s.waiter = w.p
      if (forget) {
        s.timer = setTimeout(() => safe(() => api.gone(id)), forget)
        s.timer.unref?.()
      }
      w.done.then(({ code, err }) => {
        if (s.waiter !== w.p) return
        s.waiter = null
        if (code === 2 && err.trim()) return wake(id, err.trim())
      }).catch(() => {})
    },
    async gone(sid) {
      const s = sessions.get(sid)
      if (!s) return
      quiet(s)
      sessions.delete(sid)
      await tell("SessionEnd", sid)
    },
    close() {
      closed = true
      // A report still on its way must not arrive after the goodbye.
      for (const p of busy) p.kill()
      for (const [id, s] of sessions) {
        quiet(s)
        try {
          spawnSync(JAM, ["hook", "opencode", "event"], { cwd: dir, input: input("SessionEnd", id), timeout: 2000 })
        } catch {}
      }
      sessions.clear()
    },
  }
  return api
}

const safe = async (f) => {
  try {
    return await f()
  } catch {}
}

let count = 0
const partID = () => "prt_" + Date.now().toString(16).padStart(12, "0") + "jam" + String(++count).padStart(11, "0")

async function server({ client, directory }) {
  const last = new Map() // the agent and model the human chose, kept when we start a turn
  const b = bridge({
    dir: directory,
    parentOf: async (id) => (await client.session.get({ path: { id } })).data?.parentID,
    send: (id, text) =>
      client.session.promptAsync({
        path: { id },
        body: { ...last.get(id), parts: [{ type: "text", text, synthetic: true, metadata: { jam: true } }] },
      }),
  })
  process.on("exit", b.close)
  return {
    "chat.message": (i, o) =>
      safe(async () => {
        if (o.parts.some((p) => p.metadata?.jam)) return
        last.set(i.sessionID, { agent: o.message.agent, model: o.message.model && { providerID: o.message.model.providerID, modelID: o.message.model.modelID } })
        const text = await b.prompt(i.sessionID)
        if (text) o.parts.push({ id: partID(), sessionID: i.sessionID, messageID: o.message.id, type: "text", text, synthetic: true })
      }),
    "shell.env": (i, o) =>
      safe(async () => {
        if (i.sessionID) o.env.JAM_AGENT = "opencode:" + (await b.root(i.sessionID))
      }),
    "tool.execute.before": (i, o) => b.before(i.sessionID, i.tool, o.args),
    "tool.execute.after": (i, o) =>
      safe(async () => {
        const text = await b.after(i.sessionID, i.tool, i.args)
        if (text && typeof o.output === "string") o.output += "\n\n" + text
      }),
    event: ({ event: e }) =>
      safe(async () => {
        const id = e.properties?.sessionID
        if (e.type === "session.error" && e.properties.error?.name === "MessageAbortedError" && id) await b.interrupted(id)
        if (e.type === "session.idle") await b.idle(id)
        if (e.type === "session.compacted") await b.compacted(id)
        if (e.type === "session.deleted") await b.gone(e.properties.info?.id)
      }),
    dispose: async () => {
      process.off("exit", b.close)
      b.close()
    },
  }
}

async function setup(ctx) {
  const running = new Map() // command -> session, because the shell hook does not say whose it is
  const tell = (id, text, resume) => ctx.session.synthetic({ sessionID: id, text, description: "News from jam", resume })
  const b = bridge({
    dir: ctx.location.directory,
    parentOf: async (id) => (await ctx.session.get({ sessionID: id }))?.parentID,
    send: (id, text) => tell(id, text, true),
    // OpenCode 2 lives on in the background after its window is closed. An
    // agent nobody has looked at for this long is not woken any more.
    forget: 4 * 60 * 60 * 1000,
  })
  process.on("exit", b.close)
  await ctx.session.hook("prompt", (e) =>
    safe(async () => {
      const text = await b.prompt(e.sessionID)
      if (text) await tell(e.sessionID, text, false)
    }))
  await ctx.tool.hook("execute.before", async (e) => {
    await b.before(e.sessionID, e.tool, e.input)
    if (e.input?.command) running.set(e.input.command, await b.root(e.sessionID))
  })
  await ctx.tool.hook("execute.after", (e) =>
    safe(async () => {
      if (e.input?.command) running.delete(e.input.command)
      const text = await b.after(e.sessionID, e.tool, e.input)
      if (text) await tell(e.sessionID, text, false)
    }))
  await ctx.shell.hook("create.before", (e) =>
    safe(async () => {
      const id = running.get(e.command)
      if (id) e.env.JAM_AGENT = "opencode:" + id
    }))
  const stop = new AbortController()
  safe(async () => {
    for await (const e of ctx.event.subscribe({ signal: stop.signal })) {
      const id = e.data?.sessionID
      safe(async () => {
        if (e.type === "session.execution.interrupted") await b.interrupted(id)
        if (e.type === "session.execution.succeeded") await b.idle(id)
        if (e.type === "session.compaction.ended") await b.compacted(id)
        if (e.type === "session.deleted") await b.gone(id)
      })
    }
  })
  return () => {
    stop.abort()
    process.off("exit", b.close)
    b.close()
  }
}

export default { id: "jam", server, setup }
