#!/usr/bin/env python3
"""Linux smoke test. Run python3 deploy/test_pylon_cli.py PATH_TO_BINARY."""

import json
import os
import pty
import select
import socketserver
import subprocess
import sys
import tempfile
import threading
from http.server import BaseHTTPRequestHandler
from pathlib import Path


PORTS = {"adventure-1": 17777, "adventure-2": 17778, "duels-1": 17791}
GAME = "adventure-1"
FIRST, SECOND, THIRD = "a" * 64, "b" * 64, "c" * 64


class Controller:
    """Model the /control contract, completing async transitions on the next read."""

    def __init__(self):
        self.calls = []
        self.status = {
            GAME: {"state": "stopped", "revision": "initial-revision", "selected": FIRST,
                   "canGenerate": True, "atlas": {"width": 4586, "height": 1286}, "worlds": [
                       {"id": FIRST, "name": "Adventure_205", "bytes": 3100000, "updated": 1700000000000},
                       {"id": SECOND, "name": "Adventure_206", "bytes": 3700000, "updated": 1700000060000},
                   ]},
            "adventure-2": {"state": "running", "revision": "second-revision", "selected": FIRST,
                            "canGenerate": True, "worlds": [{"id": FIRST, "name": "Adventure_204"}]},
            "duels-1": {"state": "stopped", "revision": "duels-revision", "selected": "",
                        "canGenerate": False, "worlds": []},
        }
        self.conflict = False

    def apply(self, req):
        self.calls.append(req)
        server = req["server"]
        row = self.status[server]
        action = req["action"]
        if action == "host.read":
            return 200, row
        if self.conflict:
            row["revision"] = "changed-by-another-operator"
            self.conflict = False
        if req.get("revision") != row["revision"]:
            return 409, {"error": "Server state changed. Refresh and try again."}
        if action == "host.console":
            return 200, row
        row["revision"] = f"revision-{len(self.calls)}"
        if action == "host.select":
            row["selected"] = req["world"]
            return 200, row
        if action == "host.generate":
            row["selected"] = THIRD
            row["worlds"].append({"id": THIRD, "name": req["options"]["name"], "bytes": 3700000, "updated": 1700000120000})
            return 200, {**row, "state": "generating", "selected": FIRST,
                         "generation": {"message": "Placing trees", "overall": 40, "current": 10, "evil": "crimson"}}
        pending = {"host.start": "starting", "host.stop": "stopping", "host.restart": "restarting"}
        row["state"] = "stopped" if action == "host.stop" else "running"
        return 200, {**row, "state": pending[action]}


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass  # Unix sockets have no HTTP client address to log.

    def do_POST(self):
        if self.path != "/control":
            self.send_error(404)
            return
        body = self.rfile.read(int(self.headers["Content-Length"]))
        code, result = self.server.controller.apply(json.loads(body))
        data = json.dumps(result).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)


def smoke(binary, root, socket, controller):
    config = root / "host.json"
    servers = []
    for server, port in PORTS.items():
        worlds = root / server / "Worlds"
        worlds.mkdir(parents=True)
        servers.append({"id": server, "port": port, "worldDir": str(worlds),
                        "launch": {"dir": str(worlds.parent), "executable": "/bin/false"}})
    config.write_text(json.dumps({"servers": servers}), encoding="utf-8")

    def run(*args, ok=True, write=None, world=None, options=None, answer=None, line=None):
        controller.calls.clear()
        revision = controller.status[GAME]["revision"]
        command = [binary, "--config", config, "--socket", socket, *args]
        if answer is None:
            result = subprocess.run(command, cwd=root, stdin=subprocess.DEVNULL,
                                    capture_output=True, text=True, timeout=12)
            output = result.stdout + result.stderr
            code = result.returncode
            assert "\x1b" not in output, output
        else:
            master, slave = pty.openpty()
            try:
                # These short replies fit in a single PTY buffer.
                os.write(master, (answer + "\n").encode())
                env = dict(os.environ, TERM="xterm")
                env.pop("NO_COLOR", None)
                code = subprocess.run(command, cwd=root, stdin=slave, stdout=slave,
                                      stderr=slave, env=env, timeout=12).returncode
                data = bytearray()
                while select.select([master], [], [], 0.1)[0]:
                    data.extend(os.read(master, 4096))
                output = data.decode()
            finally:
                os.close(master)
                os.close(slave)
        assert (code == 0 if ok else code > 0), (args, code, output)
        writes = []
        for req in controller.calls:
            assert req["port"] == PORTS[req["server"]], req
            if req["action"] != "host.read":
                writes.append(req)
        expected = []
        if write:
            change = {"server": GAME, "port": PORTS[GAME], "action": "host." + write,
                      "revision": revision}
            if world:
                change["world"] = world
            if options:
                change["options"] = options
            if line:
                change["command"] = line
            expected.append(change)
        assert writes == expected, (args, writes, expected)
        return output

    output = run("status")
    assert {req["server"] for req in controller.calls} == set(PORTS)
    assert all(server in output for server in PORTS), output
    assert output.splitlines()[0].split() == ["SERVER", "STATE", "PORT", "PLAYERS", "UPTIME", "WORLD"]
    assert "╭" not in output
    terminal = run("status", answer="")
    assert "╭" in terminal and "World" in terminal and "Adventure_205" in terminal, terminal
    output = run("status", GAME)
    assert "stopped" in output.lower() and "duels-1" not in output, output
    assert "Save ID" in output and FIRST[:12] in output and FIRST not in output, output
    output = run("worlds", GAME)
    assert "Adventure_205" in output and "Adventure_206" in output, output
    assert FIRST[:12] not in output and "(UTC)" not in output and "╭" not in output, output
    output = run("worlds", GAME, "--ids")
    assert FIRST[:12] in output and SECOND[:12] in output, output
    terminal = run("worlds", GAME, answer="")
    assert "╭" in terminal and "Saved" in terminal and "(UTC)" not in terminal, terminal
    assert "*" in terminal and "\x1b[32m" in terminal, terminal
    assert "--ids" in run("help", "worlds")
    assert run("__complete").splitlines() == sorted(PORTS)
    assert run("__complete", GAME).splitlines() == ["Adventure_205", "Adventure_206"]
    help_text = run("help")
    assert help_text == run("--help") and len(help_text.splitlines()) == 9 and "--" not in help_text
    assert "admin" in run("help", "console") and not controller.calls
    assert "start" in run("start", "--help") and not controller.calls
    run("start", GAME, "--corruption", ok=False)
    assert not controller.calls
    run("start", "unknown-9", ok=False)
    assert not controller.calls, controller.calls

    run("generate", GAME, "Adventure_205", ok=False)
    assert "adventure-2" in run("generate", GAME, "Adventure_204", ok=False)
    run("generate", "adventure-2", "Adventure_207", ok=False)
    run("generate", "duels-1", "Arena", ok=False)
    output = run("generate", GAME, "Adventure_207", "--evil", "crimson", write="generate",
                 options={"name": "Adventure_207", "size": "atlas", "difficulty": "classic", "evil": "crimson", "seed": ""})
    assert "Placing trees" in output and "Created  Adventure_207" in output, output
    run("select", GAME, SECOND[:12], write="select", world=SECOND)
    assert controller.status[GAME]["selected"] == SECOND
    run("select", GAME, "Adventure_205", write="select", world=FIRST)
    run("select", GAME, "Adventure_206", write="select", world=SECOND)
    run("select", GAME, "Adventure_999", ok=False)
    controller.conflict = True
    run("start", GAME, ok=False, write="start")
    assert controller.status[GAME]["state"] == "stopped"
    run("console", GAME, "adminlist", ok=False)
    run("start", GAME, write="start")
    output = run("console", GAME, "admin", "Player Name", write="console", line="admin Player Name")
    assert f"pylon logs {GAME}" in output and "Player Name" not in output and len(controller.calls) == 2, output
    run("console", GAME, "admin #3\nexit", ok=False)
    assert not controller.calls
    run("select", GAME, FIRST, ok=False)
    run("stop", GAME, ok=False)
    run("restart", GAME, ok=False)
    output = run("stop", GAME, answer="duels-1", ok=False)
    assert "cancelled" in output, output
    output = run("restart", GAME, answer=GAME, write="restart")
    assert "restarting" in output and "\x1b[32mrunning" in output, output
    run("restart", GAME, "--yes", write="restart")
    run("stop", GAME, "--yes", write="stop")
    assert controller.status[GAME]["state"] == "stopped"


def main(binary):
    with tempfile.TemporaryDirectory(prefix="pylon-cli-", dir="/tmp") as tmp:
        root = Path(tmp)
        socket = str(root / "control.sock")
        with socketserver.UnixStreamServer(socket, Handler) as server:
            server.controller = Controller()
            thread = threading.Thread(target=server.serve_forever, args=(0.05,), daemon=True)
            thread.start()
            try:
                smoke(binary, root, socket, server.controller)
            finally:
                server.shutdown()
                thread.join()
    print("Pylon CLI smoke test passed")


if __name__ == "__main__":
    if len(sys.argv) != 2 or not __debug__:
        sys.exit(__doc__)
    main(Path(sys.argv[1]).resolve(strict=True))
