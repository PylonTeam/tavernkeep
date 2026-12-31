"""Offline tests. No host socket, SSH, or real game processes are used."""

import io
import json
import shlex
import tempfile
import unittest
from contextlib import redirect_stdout
from email.parser import BytesParser
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

if __package__:
    from . import deploy
else:
    import deploy


class OperatorTests(unittest.TestCase):
    def setUp(self):
        self.addCleanup(patch.stopall)
        patch.object(deploy.subprocess, "run", side_effect=self.reply).start()
        pack = {"id": "a" * 64, "mods": [], "configs": []}
        self.view = {"revision": "revision-123456", "mode": "adventure", "active": pack,
                     "servers": [{"id": f"adventure-{i}", "port": 17000 + i, "assigned": pack}
                                 for i in (1, 2)]}
        self.calls = []
        self.actions = []
        self.states = []
        self.reject = False
        self.replace_after_deploy = False

    def reply(self, command, stdin, **kwargs):
        self.calls.append(command)
        if command[0] == "ssh":
            command = shlex.split(command[-1])
        self.assertIn(deploy.SOCKET, command)
        self.assertNotIn("X-Pylon-Actor", str(command))
        data = self.view
        if "--data-binary" not in command and self.actions and self.replace_after_deploy:
            data = dict(data, revision="changed-again")
        if "--data-binary" in command:
            body = stdin.read()
            header = command[command.index("-H") + 1]
            if header.startswith("Content-Type: multipart"):
                message = BytesParser().parsebytes(header.encode() + b"\r\n\r\n" + body)
                self.actions.append([(p.get_param("name", header="content-disposition"),
                                      p.get_filename(), p.get_payload(decode=True))
                                     for p in message.get_payload()])
                if self.reject:
                    return SimpleNamespace(returncode=0, stdout=b'{"error":"Stale package."}\n409')
            else:
                self.actions.append(json.loads(body))
                data = {"state": self.states.pop(0), "revision": "game-revision"}
        return SimpleNamespace(returncode=0, stdout=json.dumps(data).encode() + b"\n200")

    def cli(self, *args):
        with redirect_stdout(io.StringIO()) as output:
            deploy.main(list(map(str, args)))
        return output.getvalue()

    def test_seed_only_enabled_files(self):
        with tempfile.TemporaryDirectory() as temp:
            mods, cfg = Path(temp, "Mods"), Path(temp, "ModConfigs")
            mods.mkdir()
            cfg.mkdir()
            (mods / "enabled.json").write_text('["Some_Mod"]', encoding="utf-8-sig")
            (mods / "Some_Mod.tmod").write_bytes(b"\0\xff\r\n")
            (mods / "Other.tmod").write_bytes(b"ignore")
            (cfg / "Some_Mod_Server.json").write_bytes(b"{}")
            (cfg / "Other_Server.json").write_bytes(b"{}")
            (cfg / "Some_Mod.tmod").write_bytes(b"ignore")
            self.cli("init", "adventure", "--save", temp)
        self.assertEqual(self.actions, [[("mode", None, b"adventure"), ("action", None, b"init"),
            ("files", "Some_Mod.tmod", b"\0\xff\r\n"), ("files", "Some_Mod_Server.json", b"{}")]])

    def test_stage_over_mock_ssh_and_discard(self):
        with tempfile.TemporaryDirectory() as temp:
            upload = Path(temp, "Example.tmod")
            upload.write_bytes(b"sample")
            self.cli("--ssh", "operator@test", "stage", "adventure", upload)
            self.assertTrue(all(c[0] == "ssh" and str(upload) not in str(c) for c in self.calls))
            self.assertIn(("files", "Example.tmod", b"sample"), self.actions[0])
            self.assertIn(("revision", None, b"revision-123456"), self.actions[0])
        self.cli("discard", "adventure", "--revision", "revision-123")
        self.assertIn(("action", None, b"discard"), self.actions[1])

    def test_reject_unsafe_inputs(self):
        with self.assertRaises(ValueError):
            self.cli("--ssh", "host;unsafe", "status", "adventure")
        self.assertFalse(self.calls)
        with self.assertRaises(ValueError):
            self.cli("discard", "adventure", "--revision", "different")
        for targets in (["duels-1"], ["adventure-1", "adventure-1"]):
            with self.assertRaises(ValueError):
                self.cli("deploy", "adventure", "--targets", *targets)
        for file in ("enabled.json", "directory.zip", 'bad"name.tmod'):
            with self.assertRaises(ValueError):
                self.cli("stage", "adventure", file)
        self.assertFalse(self.actions)

    def test_selective_next_start_is_default(self):
        self.assertIn("revision-123", self.cli("status", "adventure"))
        self.assertFalse(self.actions)
        self.cli("deploy", "adventure", "--targets", "adventure-2")
        self.assertEqual(self.actions, [[("mode", None, b"adventure"), ("action", None, b"deploy"),
            ("revision", None, b"revision-123456"), ("targets", None, b"adventure-2")]])

    def test_restart_only_selected_running_games(self):
        self.states = ["stopped", "running", "running", "restarting"]
        self.cli("deploy", "adventure", "--all", "--restart")
        self.assertIn(("targets", None, b"adventure-1"), self.actions[2])
        self.assertIn(("targets", None, b"adventure-2"), self.actions[2])
        self.assertEqual(self.actions[-1], {"server": "adventure-2", "port": 17002,
                         "action": "host.restart", "revision": "game-revision"})
        self.assertFalse(self.states)

    def test_stopped_during_upload_or_stale_deployment_never_restarts(self):
        args = ["deploy", "adventure", "--targets", "adventure-1", "--restart"]
        self.states = ["running", "stopped"]
        self.cli(*args)
        self.states = ["running"]
        self.reject = True
        with self.assertRaisesRegex(RuntimeError, "Stale package"):
            self.cli(*args)
        self.assertTrue(all(a["action"] == "host.read" for a in self.actions if isinstance(a, dict)))

    def test_intervening_deployment_prevents_restart(self):
        self.states = ["running", "running"]
        self.replace_after_deploy = True
        with self.assertRaisesRegex(RuntimeError, "changed again"):
            self.cli("deploy", "adventure", "--targets", "adventure-2", "--restart")
        self.assertTrue(all(a["action"] == "host.read" for a in self.actions if isinstance(a, dict)))


if __name__ == "__main__":
    unittest.main()
