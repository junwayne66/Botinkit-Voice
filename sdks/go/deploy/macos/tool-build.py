"""Bind the installed, lockfile-pinned MCP SDK. Never install software on a call."""
import json
import os
from pathlib import Path
import shutil
import sys

from mcp.install import modules, node_binary

src = Path(__file__).resolve().parent
dest = Path(sys.argv[1])
try:
    node, packages = node_binary(), modules()
except SystemExit as exc:
    print(f"仅安装通话与任务功能。{exc}",file=sys.stderr)
    raise SystemExit(0)
chrome = os.getenv('CHROME') or shutil.which('google-chrome') or shutil.which('chromium')
if not chrome:
    for base in (Path('/Applications'), Path.home() / 'Applications'):
        candidate = base / 'Google Chrome.app/Contents/MacOS/Google Chrome'
        if candidate.is_file():
            chrome = str(candidate)
            break
dest.mkdir(mode=0o700, exist_ok=True)
for item in ['tools.cjs','bookmarks.json']:
    shutil.copyfile(src/item,dest/item)
shutil.copytree(src/'library',dest/'library')
(dest/'runtime.json').write_text(json.dumps(dict(modules=packages, node=node,
    chrome=str(Path(chrome).resolve()) if chrome and os.access(chrome, os.X_OK) else '')))
