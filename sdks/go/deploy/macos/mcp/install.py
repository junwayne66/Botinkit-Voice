"""Install the Mac companion's pinned servers outside the repo. Never run npm in a call."""
from pathlib import Path
import hashlib, os, shutil, subprocess, tempfile

SOURCE = Path(__file__).resolve().parent
LOCK = hashlib.sha256((SOURCE / 'package-lock.json').read_bytes()).hexdigest()
CACHE = Path.home() / 'Library/Application Support/Botinkit-Voice/本机工具' / LOCK[:16]


def node_binary():
    node = shutil.which("node")
    if not node or int(subprocess.check_output([node, "-p", "process.versions.node.split('.')[0]"])) < 24:
        raise SystemExit("MCP 文件服务需要 Node.js 24 或更新版本。")
    return str(Path(node).resolve())


def modules():
    root = CACHE / 'node_modules'
    if not (CACHE / '.ready').is_file() or (CACHE / '.ready').read_text().strip() != LOCK:
        raise SystemExit('请先运行 python3.12 sdks/go/deploy/macos/mcp/install.py')
    for entry in ('@modelcontextprotocol/server-filesystem/dist/index.js',
                  '@modelcontextprotocol/sdk/package.json', '@playwright/mcp/index.js', 'playwright/package.json'):
        if not (root / entry).is_file():
            raise SystemExit('本机工具依赖缺失，请检查本机安装目录。')
    return str(root)


if __name__ == '__main__':
    os.umask(0o077)
    node_binary()
    if not CACHE.exists():
        CACHE.parent.mkdir(parents=True, exist_ok=True)
        with tempfile.TemporaryDirectory(dir=CACHE.parent) as temp:
            work = Path(temp) / 'tools'
            work.mkdir()
            for name in ('package.json', 'package-lock.json'):
                shutil.copyfile(SOURCE / name, work / name)
            subprocess.run(['npm','ci','--ignore-scripts','--no-audit','--no-fund',
                            '--registry=https://registry.npmjs.org'], cwd=work, check=True)
            (work / '.ready').write_text(LOCK)
            work.rename(CACHE)
    modules()
    print('本机工具已就绪', LOCK[:16])
