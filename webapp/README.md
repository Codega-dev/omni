# webapp/

Drop the garnish web app build output here before `rpmbuild`. The omni RPM
installs the contents to `/usr/share/omni/webapp`, and the server serves them at
`/` (the mux catch-all) when `OMNI_WEBAPP_DIR` points at that path — reached at
`app.<domain>` (covered by the same wildcard TLS cert as the apex).

The app is the garnish designer compiled to WebAssembly with TinyGo. Build and
copy it in with the script in the garnish repo:

```sh
# in the garnish repo
scripts/build-webapp.sh            # → garnish/web/dist/{index.html,garnish.wasm,wasm_exec.js}
cp -a web/dist/. ../omni/webapp/
```

Then build the RPM as usual. The contents (`index.html`, `garnish.wasm`,
`wasm_exec.js`) are git-ignored — they are build outputs, not source.

If `webapp/` is empty at RPM build time, the package still builds; the server
just has nothing to serve at `/` and logs nothing under `webapp`.
```
