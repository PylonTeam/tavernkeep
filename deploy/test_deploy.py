"""Offline tests. No host socket, SSH, or real game processes are used."""

import io
import json
import os
import shlex
import tempfile
import unittest
from contextlib import redirect_stderr, redirect_stdout
from copy import deepcopy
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
                     "staged": dict(pack, id="b" * 64),
                     "servers": [{"id": f"adventure-{i}", "installed": pack}
                                 for i in (1, 2)]}
        self.calls = []
        self.actions = []
        self.reject = False

    def reply(self, command, stdin, **kwargs):
        self.calls.append(command)
        if command[0] == "ssh":
            command = shlex.split(command[-1])
        self.assertIn(deploy.SOCKET, command)
        self.assertNotIn("X-Pylon-Actor", str(command))
        # The deployment CLI must never call the game lifecycle endpoint.
        urls = [arg for arg in command if arg.startswith("http://")]
        if "--data-binary" in command:
            self.assertEqual(urls, ["http://host/deployments"])
            body = stdin.read()
            header = command[command.index("-H") + 1]
            self.assertTrue(header.startswith("Content-Type: multipart/form-data;"))
            message = BytesParser().parsebytes(header.encode() + b"\r\n\r\n" + body)
            fields = [(p.get_param("name", header="content-disposition"),
                       p.get_filename(), p.get_payload(decode=True)) for p in message.get_payload()]
            self.actions.append(fields)
            if self.reject:
                return SimpleNamespace(returncode=0, stdout=b'{"error":"Stale package."}\n409')
            action = next(value for key, _, value in fields if key == "action")
            if action == b"apply":
                self.view["active"] = self.view.pop("staged")
        else:
            self.assertEqual(urls, ["http://host/deployments?mode=adventure"])
        return SimpleNamespace(returncode=0, stdout=json.dumps(self.view).encode() + b"\n200")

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
        for file in ("enabled.json", "directory.zip", 'bad"name.tmod'):
            with self.assertRaises(ValueError):
                self.cli("stage", "adventure", file)
        self.assertFalse(self.actions)

    def test_deploy_updates_every_server_for_next_start(self):
        self.view["servers"].append({"id": "adventure-3"})
        self.assertIn("revision-123", self.cli("status", "adventure"))
        self.assertFalse(self.actions)
        summary = self.cli("--ssh", "operator@test", "deploy", "adventure", "--revision", "revision-123")
        self.assertEqual(self.actions, [[("mode", None, b"adventure"), ("action", None, b"apply"),
            ("revision", None, b"revision-123456")]])
        self.assertIn("default bbbbbbbbbbbb", summary)
        self.assertNotIn("staged", summary)
        self.assertEqual([row.split() for row in summary.splitlines()[-4:]], [
            ["Server", "Installed", "Next", "start"],
            ["adventure-1", "aaaaaaaaaaaa", "bbbbbbbbbbbb"],
            ["adventure-2", "aaaaaaaaaaaa", "bbbbbbbbbbbb"],
            ["adventure-3", "unknown", "bbbbbbbbbbbb"],
        ])

    def test_status_tables_show_draft_and_assignments_separately(self):
        self.view["staged"].update(
            mods=[{"name": "PylonPlayerBars", "version": "2.3.4", "hash": "c" * 40}],
            disabled=[{"name": "AtlasGen", "version": "11.1", "hash": "d" * 40}],
            configs=None,
        )
        self.view["servers"][1].pop("installed")
        plain = self.cli("status", "adventure")
        self.assertNotIn("╭", plain)
        self.assertIn("staged bbbbbbbbbbbb", plain)
        self.assertIn("adventure-2  unknown       aaaaaaaaaaaa", plain)
        mod, disabled = (row for row in plain.splitlines() if row.startswith(("Pylon", "Atlas")))
        self.assertEqual(mod.index("2.3.4"), disabled.index("11.1"))
        self.assertEqual(mod.index("cccccccccccc"), disabled.index("dddddddddddd"))
        self.assertIn("off", disabled)
        for width in (80, 32):
            with redirect_stdout(io.StringIO()) as out, patch.object(out, "isatty", return_value=True), \
                    patch.dict(os.environ, TERM="xterm", COLUMNS=str(width)):
                deploy.main(["status", "adventure"])
            lines = out.getvalue().splitlines()
            self.assertTrue(all(len(line) <= width for line in lines), lines)
            self.assertIn("PylonPlayerBars", out.getvalue())
            self.assertIn("unknown", out.getvalue())
            self.assertEqual(out.getvalue().count("╭"), 2 if width == 80 else 0)
        self.assertFalse(self.actions)

    def test_reject_deploy_without_draft_or_for_single_servers(self):
        with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
            self.cli("deploy", "adventure", "--targets", "adventure-2")
        self.assertFalse(self.calls)
        self.view.pop("staged")
        with self.assertRaisesRegex(ValueError, "Stage changes"):
            self.cli("deploy", "adventure")
        self.assertFalse(self.actions)

    def test_removed_restart_flag_fails_before_any_request(self):
        before = deepcopy(self.view)
        with redirect_stderr(io.StringIO()) as error, self.assertRaises(SystemExit) as exc:
            self.cli("--ssh", "operator@test", "deploy", "adventure", "--restart")
        self.assertEqual(exc.exception.code, 2)
        self.assertIn("--restart is no longer supported", error.getvalue())
        self.assertIn("next start", error.getvalue())
        self.assertFalse(self.calls)
        self.assertEqual(self.view, before)

    def test_stale_or_short_revision_never_posts(self):
        before = deepcopy(self.view)
        for revision in ("different", "revisio"):
            with self.assertRaisesRegex(ValueError, "Unexpected revision"):
                self.cli("deploy", "adventure", "--revision", revision)
        self.assertFalse(self.actions)
        self.assertEqual(self.view, before)

    def test_rejected_deploy_is_not_retried(self):
        before = deepcopy(self.view)
        self.reject = True
        with self.assertRaisesRegex(RuntimeError, "Stale package"):
            self.cli("deploy", "adventure")
        self.assertEqual(len(self.calls), 2)
        self.assertEqual(len(self.actions), 1)
        self.assertEqual(self.view, before)


if __name__ == "__main__":
    unittest.main()
