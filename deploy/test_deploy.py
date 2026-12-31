"""Offline tests. No host socket, SSH, or real game processes are used."""

import io
import json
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
                     "servers": [{"id": f"adventure-{i}", "assigned": pack, "installed": pack}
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
                for row in self.view["servers"]:
                    if not row.get("override") or row["assigned"] == self.view["active"]:
                        row["assigned"] = self.view["active"]
                        row.pop("override", None)
            elif action in (b"override", b"inherit"):
                pack = self.view.pop("staged") if action == b"override" else self.view["active"]
                for row in self.view["servers"]:
                    if ("targets", None, row["id"].encode()) in fields:
                        row.update(assigned=pack, override=action == b"override")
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
        for targets in (["duels-1"], ["adventure-1", "adventure-1"]):
            with self.assertRaises(ValueError):
                self.cli("deploy", "adventure", "--targets", *targets)
        for file in ("enabled.json", "directory.zip", 'bad"name.tmod'):
            with self.assertRaises(ValueError):
                self.cli("stage", "adventure", file)
        self.assertFalse(self.actions)

    def test_override_then_return_to_default(self):
        self.assertIn("revision-123", self.cli("status", "adventure"))
        self.assertFalse(self.actions)
        summary = self.cli("deploy", "adventure", "--targets", "adventure-2", "--revision", "revision-123")
        self.assertEqual(self.actions, [[("mode", None, b"adventure"), ("action", None, b"override"),
            ("revision", None, b"revision-123456"), ("targets", None, b"adventure-2")]])
        self.assertIn("default aaaaaaaaaaaa", summary)
        self.assertNotIn("staged", summary)
        self.assertIn("adventure-1  installed aaaaaaaaaaaa  next start aaaaaaaaaaaa (default)", summary)
        self.assertIn("adventure-2  installed aaaaaaaaaaaa  next start bbbbbbbbbbbb (override)", summary)

        summary = self.cli("deploy", "adventure", "--targets", "adventure-2")
        self.assertEqual(self.actions[-1], [("mode", None, b"adventure"), ("action", None, b"inherit"),
            ("revision", None, b"revision-123456"), ("targets", None, b"adventure-2")])
        self.assertIn("adventure-2  installed aaaaaaaaaaaa  next start aaaaaaaaaaaa (default)", summary)

    def test_deploy_updates_default_and_preserves_overrides(self):
        self.view["servers"][1].update(override=True, assigned={"id": "c" * 64})
        self.view["servers"].append({"id": "adventure-3", "override": True, "assigned": self.view["staged"]})
        summary = self.cli("deploy", "adventure")
        self.assertEqual(self.actions, [[("mode", None, b"adventure"), ("action", None, b"apply"),
            ("revision", None, b"revision-123456")]])
        self.assertIn("default bbbbbbbbbbbb", summary)
        self.assertIn("adventure-1  installed aaaaaaaaaaaa  next start bbbbbbbbbbbb (default)", summary)
        self.assertIn("adventure-2  installed aaaaaaaaaaaa  next start cccccccccccc (override)", summary)
        self.assertIn("adventure-3  installed unknown  next start bbbbbbbbbbbb (default)", summary)

    def test_assign_all_over_ssh_for_next_start(self):
        summary = self.cli("--ssh", "operator@test", "deploy", "adventure", "--all")
        self.assertEqual(len(self.calls), 2)
        self.assertEqual(self.actions, [[("mode", None, b"adventure"), ("action", None, b"apply"),
            ("revision", None, b"revision-123456")]])
        self.assertEqual(summary.count("installed aaaaaaaaaaaa  next start bbbbbbbbbbbb"), 2)

    def test_reject_all_with_overrides_or_default_without_draft(self):
        self.view["servers"][1].update(override=True, assigned={"id": "c" * 64})
        with self.assertRaisesRegex(ValueError, "--targets"):
            self.cli("deploy", "adventure", "--all")
        self.view.pop("staged")
        with self.assertRaisesRegex(ValueError, "Stage changes"):
            self.cli("deploy", "adventure")
        self.assertFalse(self.actions)

    def test_removed_restart_flag_fails_before_any_request(self):
        before = deepcopy(self.view)
        for targets in ([], ["--all"], ["--targets", "adventure-2"]):
            with self.subTest(targets=targets), redirect_stderr(io.StringIO()) as error:
                with self.assertRaises(SystemExit) as exc:
                    self.cli("--ssh", "operator@test", "deploy", "adventure", *targets, "--restart")
                self.assertEqual(exc.exception.code, 2)
                self.assertIn("--restart is no longer supported", error.getvalue())
                self.assertIn("next start", error.getvalue())
        self.assertFalse(self.calls)
        self.assertEqual(self.view, before)

    def test_stale_or_short_revision_never_posts(self):
        before = deepcopy(self.view)
        for revision in ("different", "revisio"):
            with self.assertRaisesRegex(ValueError, "Unexpected revision"):
                self.cli("deploy", "adventure", "--all", "--revision", revision)
        self.assertFalse(self.actions)
        self.assertEqual(self.view, before)

    def test_rejected_assignment_is_not_retried(self):
        before = deepcopy(self.view)
        self.reject = True
        with self.assertRaisesRegex(RuntimeError, "Stale package"):
            self.cli("deploy", "adventure", "--targets", "adventure-1")
        self.assertEqual(len(self.calls), 2)
        self.assertEqual(len(self.actions), 1)
        self.assertEqual(self.view, before)


if __name__ == "__main__":
    unittest.main()
