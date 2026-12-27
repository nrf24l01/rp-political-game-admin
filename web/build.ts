// Frontend build with Bun only: Bun.build + @vue/compiler-sfc plugin.
// No Vite, no npm/node/npx. Output goes to ../internal/web/static/dist for
// go:embed; the committed .gitkeep keeps the embed valid before any build.
import type { BunPlugin } from "bun"

const outdir = new URL("../internal/web/static/dist", import.meta.url).pathname

// Compiles single-file components into render functions. <script setup> with
// TypeScript is supported through compileScript; style blocks, if present,
// are injected as a <style> tag at runtime (this project keeps styles in
// style.css instead).
const vuePlugin: BunPlugin = {
  name: "vue-sfc",
  setup(builder) {
    builder.onLoad({ filter: /\.vue$/ }, async (args) => {
      const source = await Bun.file(args.path).text()
      const { parse, compileScript, compileTemplate } = await import("@vue/compiler-sfc")
      const { descriptor, errors } = parse(source, { filename: args.path })
      if (errors.length) {
        throw new AggregateError(
          errors.map((e: { message?: string }) => new Error(`[vue] ${args.path}: ${e.message ?? e}`)),
        )
      }
      const script = compileScript(descriptor, { id: "data-v" })
      const tpl = compileTemplate({
        id: "data-v",
        filename: args.path,
        source: descriptor.template?.content ?? "",
        compilerOptions: { bindingMetadata: script.bindings },
      })
      if (tpl.errors.length) {
        throw new AggregateError(
          tpl.errors.map((e: unknown) => new Error(`[vue template] ${args.path}: ${String((e as { message?: string }).message ?? e)}`)),
        )
      }
      // Turn `export default X` into a named binding so the render function
      // can be attached before the component is exported.
      const code =
        script.content.replace(/export\s+default/, "const __sfc__ =") +
        "\n" +
        tpl.code +
        "\n__sfc__.render = render;\nexport default __sfc__;\n" +
        (descriptor.styles.some((s) => s.content.trim())
          ? `const __css__ = ${JSON.stringify(descriptor.styles.map((s) => s.content).join("\n"))};\n` +
            `if (typeof document !== "undefined") { const el = document.createElement("style"); el.textContent = __css__; document.head.appendChild(el); }\n`
          : "")
      return { contents: code, loader: "ts" }
    })
  },
}

const result = await Bun.build({
  entrypoints: ["./index.html"],
  outdir,
  target: "browser",
  minify: true,
  sourcemap: "none",
  plugins: [vuePlugin],
})

if (!result.success) {
  for (const log of result.logs) console.error(log)
  process.exit(1)
}
// Keep the embed valid: go:embed all:static/dist needs at least one file,
// and rewrite the HTML-relative asset paths to absolute ones so SPA routes
// like /chronicle resolve assets from the root.
await Bun.write(`${outdir}/.gitkeep`, "")
const indexPath = `${outdir}/index.html`
const html = await Bun.file(indexPath).text()
await Bun.write(indexPath, html.replaceAll(/(src|href)="\.\//g, '$1="/'))
console.log(`built ${result.outputs.length} files -> ${outdir}`)
