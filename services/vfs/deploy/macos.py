"""Run the Mac development VFS on Docker Desktop. No inference runs in the image."""
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlsplit

DOCKER = ["docker", "--context", "desktop-linux"]
NAME = "botinkit-voice-vfs-mac"
NETWORK = "botinkit-voice-mac"
OWNER = "com.botinkit.voice.mac"
STATE = Path.home() / "Library/Application Support/Botinkit-Voice/gateway"


def docker(*args):
    return subprocess.run([*DOCKER, *args], capture_output=True, check=True,
                          text=True, timeout=90).stdout.strip()


def gateway(env_file):
    # Select only these two literal assignments. Never source a shell file.
    values = {}
    with env_file.open(encoding="utf-8") as src:
        for line in src:
            match = re.fullmatch(r"(VOICE_BASE_URL|VOICE_API_KEY)\s*=\s*(.*)", line.strip())
            if not match:
                continue
            name, value = match.groups()
            if name in values:
                raise ValueError
            if value.startswith(("'", '"')):
                if len(value) < 2 or value[-1] != value[0]:
                    raise ValueError
                value = value[1:-1]
            if not value or any(c.isspace() for c in value):
                raise ValueError
            values[name] = value
    url = urlsplit(values["VOICE_BASE_URL"])
    if (url.scheme != "https" or not url.hostname or url.username is not None
            or url.query or url.fragment or url.path.rstrip("/") not in ("", "/v1")):
        raise ValueError
    base = url._replace(path="/v1/").geturl()
    stages = {kind: dict(url=base, protocol="https", key_env="VFS_CASCADE_KEY",
                         model=model, probe="request", timeout_ms=25000)
              for kind, model in (("asr", "asr"), ("llm", "botinkit"), ("tts", "tts"))}
    stages["asr"]["rolling_ms"] = 1400
    stages["llm"]["board"] = True
    return {"config.yaml": json.dumps({"stages": stages}), "key": values["VOICE_API_KEY"]}


def publish_config(files):
    STATE.mkdir(mode=0o700, parents=True, exist_ok=True)
    if STATE.is_symlink() or STATE.stat().st_uid != os.getuid():
        raise ValueError
    STATE.chmod(0o700)
    if set(p.name for p in STATE.iterdir()) - files.keys():
        raise SystemExit("Unexpected files in private gateway directory.")
    for name, value in files.items():
        with tempfile.NamedTemporaryFile("w", dir=STATE, delete=False) as dest:
            dest.write(value)
        os.replace(dest.name, STATE / name)


def image(binary):
    # Send only the Linux executable and public TLS roots to the build daemon.
    tag = "botinkit-voice/vfs-mac:" + hashlib.sha256(binary.read_bytes()).hexdigest()[:16]
    with tempfile.TemporaryDirectory() as root:
        tmp = Path(root)
        shutil.copyfile(binary, tmp / "vfs")
        shutil.copyfile("/etc/ssl/cert.pem", tmp / "ca.crt")
        # COPY --chmod=0444 would also remove search permission on the new /etc
        # in a scratch image. Set only the bundle's mode before copying.
        (tmp / "ca.crt").chmod(0o444)
        (tmp / "Dockerfile").write_text("""FROM scratch
COPY --chmod=0555 vfs /vfs
COPY ca.crt /etc/ssl/certs/ca-certificates.crt
HEALTHCHECK --interval=15s --timeout=5s --start-period=3s --retries=3 CMD ["/vfs","ready"]
ENTRYPOINT ["/vfs"]
CMD ["serve"]
""")
        docker("build", "--network=none", "--pull=false", "--label", OWNER + "=1", "-t", tag, root)
    return tag


def voice_storage(parent):
    # Keep the vault out of both the disposable container and the image.
    vault, secret = parent / "vfs-voices", parent / "vfs-voice-key"
    for directory in (vault, secret):
        directory.mkdir(mode=0o700, parents=True, exist_ok=True)
        if directory.is_symlink() or directory.stat().st_uid != os.getuid() or directory.stat().st_mode & 0o077:
            raise ValueError
    key = secret / "key"
    if not key.exists():
        if any(vault.iterdir()):
            raise SystemExit("Existing voiceprint storage requires its original key.")
        with os.fdopen(os.open(key, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), "wb") as file:
            file.write(os.urandom(32))
    if (key.is_symlink() or not key.is_file() or key.stat().st_size != 32
            or key.stat().st_uid != os.getuid() or key.stat().st_mode & 0o077):
        raise ValueError
    return vault, secret


def launch(binary):
    link = STATE.parent / "link"
    link.mkdir(mode=0o700, parents=True, exist_ok=True)
    if link.is_symlink() or link.stat().st_uid != os.getuid():
        raise ValueError
    link.chmod(0o700)
    source = Path(os.getenv("VOICE_ENV_FILE") or Path.home() / ".config/botinkit-voice/gateway.env")
    files = gateway(source.expanduser())
    if NAME in docker("ps", "-a", "--format", "{{.Names}}").splitlines():
        raise SystemExit("Container name in use. Start the existing VFS or remove only your stopped test instance.")
    tag = image(binary)
    if NETWORK not in docker("network", "ls", "--format", "{{.Name}}").splitlines():
        docker("network", "create", "--driver", "bridge", "--label", OWNER + "=1", NETWORK)
    network = json.loads(docker("network", "inspect", NETWORK))[0]
    if (network.get("Labels") or {}).get(OWNER) != "1" or network["Containers"]:
        raise SystemExit("Dedicated Docker network unavailable.")
    peer = ipaddress.IPv4Address(network["IPAM"]["Config"][0]["Gateway"])
    address = peer + 1
    uid, gid = os.getuid(), os.getgid()
    publish_config(files)
    vault, secret = voice_storage(STATE.parent)
    tasks = STATE.parent / "生活助理"
    tasks.mkdir(mode=0o700, exist_ok=True)
    if tasks.is_symlink() or tasks.stat().st_uid != uid or tasks.stat().st_mode & 0o077:
        raise ValueError
    docker("run", "--detach", "--name", NAME, "--label", OWNER + "=1",
           "--read-only", "--security-opt=no-new-privileges", "--cap-drop=ALL",
           "--user", f"{uid}:{gid}", "--network", NETWORK, "--ip", str(address),
           "-p", "127.0.0.1:38112:38102",
           "--tmpfs", f"/run/vfs:rw,nosuid,nodev,noexec,size=4m,uid={uid},gid={gid},mode=0700",
           "--mount", f"type=bind,source={STATE},target=/run/gateway,readonly",
           "--mount", f"type=bind,source={link},target=/run/mac,readonly",
           "--mount", f"type=bind,source={secret},target=/run/voiceprint-key,readonly",
           "--mount", f"type=bind,source={vault},target=/var/lib/vfs-voices",
           "--mount", f"type=bind,source={tasks},target=/var/lib/vfs-tasks",
           "-e", "VFS_MAC_TASKS=/var/lib/vfs-tasks",
           "-e", "VFS_MAC_PROFILES=1", "-e", "VFS_MAC_LINK=1", "-e", f"VFS_BIND={address}", "-e", f"VFS_PEERS={peer}",
           "-e", "VFS_RUNTIME_DIR=/run/vfs", "-e", "VFS_CONFIG=/run/gateway/config.yaml",
           "-e", "VFS_CASCADE_KEY_FILE=/run/gateway/key", tag)
    for _ in range(25):
        if docker("inspect", "-f", "{{.State.Health.Status}}", NAME) == "healthy":
            print(NAME, "healthy", tag)
            return
        time.sleep(1)
    raise SystemExit("VFS readiness timed out. Check the dedicated container.")


if __name__ == "__main__":
    os.umask(0o077)
    if len(sys.argv) != 2:
        raise SystemExit("Usage: macos.py <Linux VFS binary>")
    try:
        launch(Path(sys.argv[1]))
    except (OSError, ValueError, KeyError, IndexError):
        raise SystemExit("Check local voice gateway settings, Docker Desktop and file permissions.")
    except subprocess.SubprocessError as err:
        raise SystemExit("Docker Desktop operation failed: " + err.cmd[len(DOCKER)])
