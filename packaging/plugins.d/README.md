# Plugin roster drop-ins

One JSON file per plugin package, installed to `/usr/share/omni/plugins.d/`.
The server reads this directory on boot and upserts each file into the
plugin's `plugins` row, so installing a plugin RPM makes it
known without any change to the server.

    {
      "name":    "git",
      "package": "omni-git-plugin",
      "unit":    "omni-git-plugin.service"
    }

- `name` — stable short id; also the key the plugin announces in its
  registration frame and the key its health series is recorded under.
- `package` — the RPM `omni provision` installs.
- `unit` — the systemd unit it starts.

`package` and `unit` are owned by the package: an upgrade that renames a unit
takes effect on the next boot. `enabled` and `desired_version` are operator
decisions and are never overwritten by a drop-in - disable a plugin and it
stays disabled across upgrades. The trust verdict (`approved`) follows the
`PLUGIN_TRUST` policy: under the default `packaged` a drop-in's row is created
approved, and a row an earlier registration left pending is promoted when its
drop-in lands, because installing the package is the trust decision; under
`manual` every row lands pending until an administrator approves it (POST
/plugins/approve with the row id). A `rejected` row is an operator decision
under either policy and stays rejected.

Runtime toggles: the plugins page flips `enabled` through
POST /plugins/enable|disable with the row id. The DB flip is the
enforcement — the server registers a disabled plugin dark (recorded,
never routed) and reattaches the live session so it lands there within
a second. Convergence stopping the disabled unit is a courtesy to
reclaim its RSS, not what makes disable true: the server drops the
converge trigger (`/var/lib/omni/converge-requested`);
`omni-converge.path` runs `omni converge-plugins` as root to start
runnable units and stop the rest. In dev the supervised server
(`omni dev`) does both sides itself — same switch, process backend
instead of systemd.

A plugin RPM ships its own file here (`%{_datadir}/omni/plugins.d/<name>.json`).
An official plugin built from its own repo ships the same file from its own
spec: mci (`../mci`, large and optional) installs `plugins.d/mci.json`
(`{"name": "mci", "package": "mci-plugin", "unit": "mci-plugin.service"}`)
from `mci-plugin.spec`, so it is trusted and packaged like the plugins here.
An external plugin that is not packaged as an RPM does the same, or its
operator's row arrives via registration (externally managed: no package,
never converged).
