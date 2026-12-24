import json
import os
from pathlib import Path
import stat
import tempfile
import unittest
from unittest.mock import patch

import macos


class DeploymentTest(unittest.TestCase):
    def test_scratch_image_keeps_etc_searchable_and_build_context_minimal(self):
        def check_build(*args):
            context = Path(args[-1])
            self.assertEqual({f.name for f in context.iterdir()}, {"Dockerfile", "ca.crt", "vfs"})
            self.assertEqual(stat.S_IMODE((context / "ca.crt").stat().st_mode), 0o444)
            self.assertIn("COPY ca.crt /etc/ssl/certs/ca-certificates.crt",
                          (context / "Dockerfile").read_text().splitlines())
            self.assertIn("--network=none", args)

        with tempfile.TemporaryDirectory() as tmp, patch.object(macos, "docker", side_effect=check_build) as build:
            executable = Path(tmp) / "vfs"
            executable.write_bytes(b"test-executable")
            macos.image(executable)
            build.assert_called_once()

    def test_only_selected_assignments_and_read_only_route_contract(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            env = root / "settings"
            marker = root / "must-not-exist"
            env.write_text(f"UNUSED=$(touch {marker})\n"
                           'VOICE_API_KEY="synthetic-only"\n'
                           "VOICE_BASE_URL=https://voice.example.invalid/v1/\n")
            files = macos.gateway(env)
            self.assertFalse(marker.exists())
            self.assertEqual(set(files), {"config.yaml", "key"})
            self.assertEqual(files["key"], "synthetic-only")
            self.assertNotIn(files["key"], files["config.yaml"])
            config = json.loads(files["config.yaml"])["stages"]
            self.assertEqual({k: s["model"] for k, s in config.items()},
                             {"asr": "asr", "llm": "botinkit", "tts": "tts"})
            for stage in config.values():
                self.assertEqual(stage["url"], "https://voice.example.invalid/v1/")
                self.assertEqual(stage["key_env"], "VFS_CASCADE_KEY")
                self.assertEqual(stage["probe"], "request")
            state = root / "gateway"
            with patch.object(macos, "STATE", state):
                macos.publish_config(files)
                self.assertEqual(stat.S_IMODE(state.stat().st_mode), 0o700)
                for path in state.iterdir():
                    self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o600)
                    self.assertEqual(path.stat().st_uid, os.getuid())
                (state / "unrelated").touch()
                with self.assertRaises(SystemExit):
                    macos.publish_config(files)

    def test_untrusted_or_ambiguous_route_fails_locally(self):
        with tempfile.TemporaryDirectory() as tmp:
            env = Path(tmp) / "settings"
            for target in ("http://voice.example.invalid", "https://user@voice.example.invalid",
                           "https://voice.example.invalid/?redirect=true", "https://voice.example.invalid/api",
                           "https://voice.example.invalid\nVOICE_API_KEY=another"):
                env.write_text(f"VOICE_API_KEY=fixture\nVOICE_BASE_URL={target}\n")
                with self.assertRaises(ValueError):
                    macos.gateway(env)

    def test_voice_storage_is_private_persistent_and_never_resets_a_locked_vault(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            previous = os.umask(0o022)
            try:
                vault, secret = macos.voice_storage(root)
            finally:
                os.umask(previous)
            key = secret / "key"
            expected = key.read_bytes()
            self.assertEqual(len(expected), 32)
            self.assertEqual(stat.S_IMODE(key.stat().st_mode), 0o600)
            self.assertEqual(stat.S_IMODE(vault.stat().st_mode), 0o700)
            (vault / "voices.box").write_bytes(b"test")
            self.assertEqual((vault, secret), macos.voice_storage(root))
            self.assertEqual(expected, key.read_bytes())
            key.chmod(0o644)
            with self.assertRaises(ValueError):
                macos.voice_storage(root)
            key.unlink()
            with self.assertRaises(SystemExit):
                macos.voice_storage(root)
            self.assertFalse(key.exists())
            self.assertEqual((vault / "voices.box").read_bytes(), b"test")
