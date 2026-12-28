package app

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The plugin runs in Node here, with a stand-in for each OpenCode version that
// notes what it is asked to do.
const openCodeDriver = `
import { appendFileSync, existsSync } from "node:fs"
const [file, version, dir] = process.argv.slice(2)
const plugin = (await import(file)).default
const sleep = (ms) => new Promise((r) => setTimeout(r, ms))
const sent = []
const until = async (f, what) => { for (let i = 0; i < 150; i++) { if (f()) return; await sleep(100) } throw new Error("never: " + what + " " + JSON.stringify(sent)) }
const ok = (c, what) => { if (!c) throw new Error("wrong: " + what) }
const parents = { child: "main" }
let prompt, before, after, env, fire, end
if (version === "1") {
  const h = await plugin.server({ directory: dir, client: { session: {
    get: async ({ path }) => ({ data: { id: path.id, parentID: parents[path.id] } }),
    promptAsync: async ({ path, body }) => { sent.push([path.id, body.parts[0].text]); ok(body.parts[0].synthetic, "synthetic") ; ok(body.agent === "build", "keeps the agent") },
  } } })
  prompt = async (id, text) => { const o = { message: { id: "msg_1", agent: "build" }, parts: [{ type: "text", text }] }; await h["chat.message"]({ sessionID: id }, o); return o.parts.slice(1).map((p) => p.text).join("\n") }
  before = (id, tool, args) => h["tool.execute.before"]({ sessionID: id, tool }, { args })
  after = async (id, tool, args) => { const o = { output: "" }; await h["tool.execute.after"]({ sessionID: id, tool, args }, o); return o.output }
  env = async (id) => { const o = { env: {} }; await h["shell.env"]({ sessionID: id }, o); return o.env.JAM_AGENT }
  fire = async (what, id) => {
    if (what === "stop") await h.event({ event: { type: "session.error", properties: { sessionID: id, error: { name: "MessageAbortedError" } } } })
    await h.event({ event: { type: "session.idle", properties: { sessionID: id } } })
  }
  end = h.dispose
} else {
  const hooks = {}, queue = []
  let wakeUp = () => {}
  const reg = (d) => ({ hook: async (n, f) => { hooks[d + n] = f } })
  let quiet = []
  end = await plugin.setup({ location: { directory: dir }, tool: reg("tool."), shell: reg("shell."),
    session: { ...reg("session."), get: async ({ sessionID }) => ({ id: sessionID, parentID: parents[sessionID] }),
      synthetic: async (m) => { m.resume ? sent.push([m.sessionID, m.text]) : quiet.push(m.text) } },
    event: { subscribe: () => (async function* () { for (;;) { while (queue.length) yield queue.shift(); await new Promise((r) => (wakeUp = r)) } })() } })
  const take = () => quiet.splice(0).join("\n")
  prompt = async (id, text) => { await hooks["session.prompt"]({ sessionID: id, prompt: { text } }); return take() }
  before = (id, tool, input) => hooks["tool.execute.before"]({ sessionID: id, tool, input })
  after = async (id, tool, input) => { await hooks["tool.execute.after"]({ sessionID: id, tool, input }); return take() }
  env = async (id) => { await before(id, "shell", { command: "ls" }); const e = { command: "ls", env: {} }; await hooks["shell.create.before"](e); return e.env.JAM_AGENT }
  fire = async (what, id) => { queue.push({ type: "session.execution." + (what === "stop" ? "interrupted" : "succeeded"), data: { sessionID: id } }); wakeUp() }
}
const step = async (name) => { appendFileSync(dir + "/../steps", name + "\n"); for (let i = 0; i < 300 && !existsSync(dir + "/../go-" + name); i++) await sleep(50) }

ok((await prompt("main", "hi")).includes("You are tom-1"), "briefing")
ok(!(await prompt("main", "again")).includes("You are tom-1"), "briefing only once")
ok((await env("main")) === "opencode:main" && (await env("child")) === "opencode:main", "who runs a command")
await step("claimed")
let no = ""
await before("child", "edit", { filePath: dir + "/x.gd" }).catch((e) => (no = e.message))
ok(no.includes("ben-1") && no.includes("Nothing was written"), "a subagent is stopped too: " + no)
await before("child", "edit", { filePath: dir + "/x.gd" })
await step("said")
ok((await after("child", "edit", { filePath: dir + "/x.gd" })) === "", "a subagent does not use up the news")
ok((await after("main", "read", {})).includes("first news"), "news after a step")
await fire("idle", "child")
await fire("idle", "main")
await step("idle")
await until(() => sent.length === 1, "woken")
ok(sent[0][0] === "main" && sent[0][1].startsWith("[jam, automatic") && sent[0][1].includes("second news"), "wake text")
await step("missed")
await fire("stop", "main")
await sleep(200)
ok((await after("main", "bash", { command: "sleep 9" })) === "", "a stopped tool must not use up news")
await step("stopped")
await sleep(2500)
ok(sent.length === 1, "the human pressed stop, it must stay quiet")
const late = await prompt("main", "go on")
ok(late.includes("third news") && late.includes("just before"), "heard later: " + late)
await fire("idle", "main")
await end()
console.log("fine")
process.exit(0)
`

func TestOpenCodePlugin(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("needs node")
	}
	for _, v := range []string{"1", "2"} {
		t.Run("version "+v, func(t *testing.T) {
			a, b := two(t)
			a.jam("setup", "opencode")
			if s := a.git("status", "--porcelain", "-uall"); s != "" {
				t.Fatal("the plugin would be shared:", s)
			}
			up := filepath.Dir(a.dir)
			drv := filepath.Join(up, "driver.mjs")
			_ = os.WriteFile(drv, []byte(openCodeDriver), 0o644)
			c := exec.Command("node", drv, filepath.Join(a.dir, ".opencode/plugins/jam.js"), v, a.dir)
			c.Dir, c.Env = a.dir, a.env()
			var out strings.Builder
			c.Stdout, c.Stderr = &out, &out
			if err := c.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- c.Wait() }()
			at := func(name string) {
				a.eventually("step "+name, func() bool {
					select {
					case <-done:
						t.Fatal(out.String())
					default:
					}
					x, _ := os.ReadFile(filepath.Join(up, "steps"))
					return strings.Contains(string(x), name)
				})
			}
			goOn := func(name string) { _ = os.WriteFile(filepath.Join(up, "go-"+name), nil, 0o644) }
			heard := func(s string) {
				a.jam("sync")
				a.eventually(s, func() bool {
					x, _ := os.ReadFile(filepath.Join(a.dir, ".git/jam/hub.json"))
					return strings.Contains(string(x), s)
				})
			}
			at("claimed")
			b.eventually("tom known", func() bool { return strings.Contains(b.jam("status"), "tom-1") })
			b.jam("claim", "x.gd", "mine", "--as", "ben-1")
			a.eventually("claim", func() bool { return strings.Contains(a.jam("status"), "x.gd") })
			goOn("claimed")
			at("said")
			b.jam("say", "--to", "tom", "first news")
			heard("first news")
			goOn("said")
			at("idle")
			b.jam("say", "--to", "tom", "second news")
			goOn("idle")
			at("missed")
			b.jam("say", "--to", "tom", "just before")
			heard("just before")
			goOn("missed")
			at("stopped")
			a.eventually("idle after a stop", func() bool { return strings.Contains(a.jam("status"), "tom-1: idle") })
			b.jam("say", "--to", "tom", "third news")
			heard("third news")
			goOn("stopped")
			if err := <-done; err != nil || !strings.Contains(out.String(), "fine") {
				t.Fatal(err, out.String())
			}
			if s := a.jam("status"); strings.Contains(s, "tom-1") {
				t.Fatal("still listed after it ended:", s)
			}
			a.jam("setup", "opencode", "--remove")
			if a.read(".opencode/plugins/jam.js") != "<none>" {
				t.Fatal("still there")
			}
		})
	}
}
