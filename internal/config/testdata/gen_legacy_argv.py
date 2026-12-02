"""Regenerate legacy_argv.json from legacy_crontab.txt using the OLD Python code.

Usage (read-only use of the old repo; no bytecode is written):
  PYTHONDONTWRITEBYTECODE=1 python3 -B gen_legacy_argv.py /home/vpnpanel/mirror-manager \
      legacy_crontab.txt > legacy_argv.json

For every task it reproduces exactly what the old system did:
seed.parse_crontab -> seed.import_crontab's flag handling (drop --stats, keep
everything else, MATRIX lookup) -> adapters.rsync.build_argv.  Shell-script
tasks are reported as the old ShellScriptAdapter argv ["/bin/sh", <script>].
"""
import json
import os
import sys
import types

old_repo, crontab = sys.argv[1], sys.argv[2]
sys.path.insert(0, os.path.join(old_repo, "app"))
from mirrormgr.seed import MATRIX, parse_crontab  # noqa: E402
from mirrormgr.adapters.rsync import build_argv  # noqa: E402

out = {}
with open(crontab, encoding="utf-8") as f:
    entries = parse_crontab(f.read())
by_script = {m["script"]: k for k, m in MATRIX.items() if m.get("script")}
for e in entries:
    key = by_script.get(e.get("script")) if e["adapter"] == "shell-script" else e["destination"]
    meta = MATRIX[key]
    if meta["adapter"] == "shell-script":
        out[meta["name"]] = {"argv": ["/bin/sh", e["script"]], "legacy_lock": e.get("legacy_lock")}
        continue
    flags = [x for x in e.get("flags", []) if not x.startswith("--stats")]
    cfg = types.SimpleNamespace(excludes=e.get("excludes", []), flags=flags, bwlimit_kbps=None,
                                source=e["source"], destination=key)
    out[meta["name"]] = {"argv": build_argv(cfg), "legacy_lock": e.get("legacy_lock") or meta.get("legacy")}
assert len(out) == 22, len(out)
json.dump(out, sys.stdout, indent=1, sort_keys=True)
print()
