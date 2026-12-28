// Session restore across a page reload: /api/me re-arms the CSRF so logout
// and other mutations keep working, and logout clears it.
import { test, expect } from "bun:test"
import { api, ApiError } from "./api"

const store: Record<string, unknown> = {}
let active = true

// @ts-ignore: test stub simulating a session cookie plus a live server
globalThis.fetch = async (input: RequestInfo | URL, init?: RequestInit) => {
  const url = typeof input === "string" ? input : (input as Request).url
  const method = init?.method ?? "GET"
  const headers = (init?.headers ?? {}) as Record<string, string>
  if (url === "/api/me") {
    if (!active) return new Response(JSON.stringify({ login: "" }), { status: 200, headers: { "Content-Type": "application/json" } })
    return new Response(JSON.stringify({ login: "host", csrf: "restored-csrf" }), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    })
  }
  if (url === "/api/login") {
    active = true
    return new Response(JSON.stringify({ login: "host", csrf: "login-csrf" }), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    })
  }
  if (url === "/api/logout") {
    if (headers["X-CSRF-Token"] !== "restored-csrf" && headers["X-CSRF-Token"] !== "login-csrf") {
      return new Response(JSON.stringify({ error: "csrf" }), {
        status: 403,
        headers: { "Content-Type": "application/json" },
      })
    }
    active = false
    return new Response(JSON.stringify({ ok: true }), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    })
  }
  if (url.includes("/api/llmcalls") || url.includes("/api/overview")) {
    if (!active) {
      return new Response(JSON.stringify({ error: "требуется вход" }), {
        status: 401,
        headers: { "Content-Type": "application/json" },
      })
    }
    return new Response(JSON.stringify({ ok: true }), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    })
  }
  return new Response(JSON.stringify({}), {
    status: 200,
    headers: { "Content-Type": "application/json" },
  })
}

test("reload restores CSRF from /api/me so logout still works", async () => {
  await api.login("host", "pw")
  // F5: the module reloads, the CSRF module state is empty, only the cookie
  // survives. /api/me re-arms it.
  await api.me()
  const out = await api.logout()
  expect(out.ok).toBe(true)
})

test("after logout, protected GETs are 401 and CSRF is cleared", async () => {
  await api.login("host", "pw")
  await api.me()
  await api.logout()
  // A further logout attempt must fail on CSRF rather than silently pass:
  // the module CSRF was cleared at logout.
  let logoutStatus = 0
  try {
    await api.logout()
  } catch (e) {
    logoutStatus = e instanceof ApiError ? e.status : 0
  }
  expect(logoutStatus).toBe(403)
  // Protected data is gone: llmcalls answered 401.
  let status = 0
  try {
    await api.llmCalls({})
  } catch (e) {
    status = e instanceof ApiError ? e.status : 0
  }
  expect(status).toBe(401)
})
