// Dev server: Bun.serve serves the built UI from internal/web/static/dist and
// proxies /api and /api/stream to the local game process on 127.0.0.1:8080.
// Usage: bun run dev.ts (after `bun run build`).
const target = "http://127.0.0.1:8080"
const dist = new URL("../internal/web/static/dist", import.meta.url).pathname

const index = await Bun.file(`${dist}/index.html`).text()

Bun.serve({
  port: 8081,
  async fetch(req) {
    const url = new URL(req.url)
    if (url.pathname.startsWith("/api/")) {
      const proxied = new Request(target + url.pathname + url.search, req)
      return fetch(proxied)
    }
    const file = Bun.file(dist + url.pathname)
    if (url.pathname !== "/" && (await file.exists())) return new Response(file)
    return new Response(index, { headers: { "Content-Type": "text/html; charset=utf-8" } })
  },
})
console.log("dev UI on http://127.0.0.1:8081 -> API proxy -> " + target)
