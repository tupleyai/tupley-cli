// Before each model step that follows a tool call, and when a turn ends, this
// exports the session to .tupley/opencode and runs `tupley save --hook`.
// It never throws, so a failed save cannot break the session.
import { spawn } from "node:child_process"
import { mkdir, rename, rm, writeFile } from "node:fs/promises"
import path from "node:path"
import { fileURLToPath } from "node:url"

const TUPLEY = "__TUPLEY_BIN__"
const OPENCODE = process.env.TUPLEY_OPENCODE_BIN || "opencode"
const TIMEOUT_MS = 120_000
// This file is <workspace>/.opencode/plugins/tupley.js.
const WORKSPACE = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..")

function run(command, args, input, cwd) {
  return new Promise((resolve, reject) => {
    const child = spawn(command, args, { cwd, stdio: ["pipe", "pipe", "pipe"] })
    const out = []
    const err = []
    const timer = setTimeout(() => child.kill("SIGKILL"), TIMEOUT_MS)
    child.stdout.on("data", (d) => out.push(d))
    child.stderr.on("data", (d) => err.push(d))
    child.stdin.on("error", () => {})
    child.on("error", (e) => (clearTimeout(timer), reject(e)))
    child.on("close", (code) => {
      clearTimeout(timer)
      if (code === 0) resolve(Buffer.concat(out))
      else reject(new Error(`${path.basename(command)} exited with ${code}: ${Buffer.concat(err).toString().slice(-500)}`))
    })
    child.stdin.end(input ?? "")
  })
}

async function exportSession(id) {
  const dir = path.join(WORKSPACE, ".tupley", "opencode")
  const data = await run(OPENCODE, ["session", "export", id], undefined, WORKSPACE)
  if (JSON.parse(data.toString())?.info?.id !== id) throw new Error("export does not contain the session")
  await mkdir(dir, { recursive: true })
  const tmp = path.join(dir, `.${id}.${process.pid}.${Date.now()}.tmp`)
  try {
    await writeFile(tmp, data, { mode: 0o600 })
    await rename(tmp, path.join(dir, `${id}.json`))
  } catch (e) {
    await rm(tmp, { force: true })
    throw e
  }
}

export default {
  id: "tupley",
  async setup(ctx) {
    const pending = new Map() // session ID -> last tool since the last save
    let queue = Promise.resolve()

    // A subagent works in a child session; the root session is what resumes.
    async function rootSession(id) {
      for (let i = 0; i < 20; i++) {
        const parent = (await ctx.session.get({ sessionID: id }))?.parentID
        if (!parent) return id
        id = parent
      }
      throw new Error("session parents nest too deeply")
    }

    async function save(sessionID, event, tool) {
      try {
        const id = await rootSession(sessionID)
        const payload = { hook_event_name: event, session_id: id, tool_name: tool, cwd: ctx.location?.directory ?? WORKSPACE }
        try {
          await exportSession(id)
        } catch (e) {
          payload.export_error = String(e?.message ?? e)
        }
        await run(TUPLEY, ["save", "--hook"], JSON.stringify(payload), WORKSPACE)
      } catch (e) {
        console.error("tupley: checkpoint failed:", e?.message ?? e)
      }
    }
    const enqueue = (...args) => (queue = queue.then(() => save(...args)))

    await ctx.tool.hook("execute.after", (event) => {
      pending.set(event.sessionID, event.tool)
    })
    // The export leaves out a step that is still running, so save when the next
    // step begins: by then the tool calls and their results are recorded.
    await ctx.session.hook("experimental.step", async (event) => {
      const tool = pending.get(event.sessionID)
      if (tool === undefined) return
      pending.delete(event.sessionID)
      await enqueue(event.sessionID, "tool", tool)
    })
    await ctx.session.hook("experimental.idle", async (event) => {
      pending.delete(event.sessionID)
      await enqueue(event.sessionID, "stop")
    })
  },
}
