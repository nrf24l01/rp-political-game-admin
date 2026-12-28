// API client tests with a stubbed fetch: session, CSRF on mutations, and the
// import/llmlog query building.
import { test, expect } from "bun:test"
import { api, ApiError } from "./api"

const calls: { method: string; path: string; headers: Record<string, string>; body?: unknown }[] = []

// @ts-ignore: test stub
globalThis.fetch = async (input: RequestInfo | URL, init?: RequestInit) => {
  const url = typeof input === "string" ? input : (input as Request).url
  const headers = (init?.headers ?? {}) as Record<string, string>
  calls.push({ method: init?.method ?? "GET", path: url, headers, body: init?.body })
  let payload: unknown = { ok: true }
  if (url.includes("/api/me")) payload = { login: "host", csrf: "c1" }
  if (url.includes("/api/login")) payload = { login: "host", csrf: "c1" }
  if (url.includes("/api/events")) payload = { events: [{ msg_id: 1, rev: 1 }] }
  if (/\/api\/llmcalls\/[0-9a-f-]+$/.test(url)) payload = { attempt_id: "a1", status: "ok" }
  else if (url.includes("/api/llmcalls")) payload = { calls: [{ attempt_id: "a1", status: "ok" }] }
  if (url.includes("/api/knowledge")) payload = { day: "1936-06-02", snapshot: 1, facts: [], sources: [] }
  if (url.includes("/api/import")) payload = { status: "done", total: 2, done: 2 }
  return new Response(JSON.stringify(payload), {
    status: 200,
    headers: { "Content-Type": "application/json" },
  })
}

test("login stores CSRF and mutations send it", async () => {
  await api.login("host", "pw")
  await api.addEvent({ country: "DE", day: "", text: "x", source: "" })
  const mut = calls.find((c) => c.method === "POST" && c.path === "/api/events")
  expect(mut).toBeDefined()
  expect(mut!.headers["X-CSRF-Token"]).toBe("c1")
})

test("events query carries filters", async () => {
  await api.events({ country: "DE", query: "мобилизация", limit: 10 })
  const get = calls.filter((c) => c.path.startsWith("/api/events")).at(-1)!
  expect(get.path).toContain("country=DE")
  expect(get.path).toContain("query=")
})

test("llm log list and detail", async () => {
  const list = await api.llmCalls({ stage: "battle", status: "ok", limit: 5 })
  expect(list.calls.length).toBe(1)
  const q = calls.filter((c) => c.path.startsWith("/api/llmcalls?")).at(-1)!.path
  expect(q).toContain("stage=battle")
  expect(q).toContain("status=ok")
  const one = await api.llmCall("a1")
  expect(one.attempt_id).toBe("a1")
})

test("import state parses status", async () => {
  const st = await api.importState()
  expect(st.status).toBe("done")
  expect(st.done).toBe(2)
})

test("ApiError surfaces server text", () => {
  const e = new ApiError(400, "неверный запрос")
  expect(e.status).toBe(400)
  expect(e.message).toBe("неверный запрос")
})
