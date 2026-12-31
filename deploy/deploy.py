#!/usr/bin/env python3
"""Manage gamemode releases through the same private controller as Tavernkeep.

python deploy.py init adventure --save /pylon/servers/adventure-1/save
python deploy.py --ssh operator@host stage adventure Mod.tmod Mod_Config.json
python deploy.py --ssh operator@host deploy adventure

Files are read on the machine running this script. Servers follow the
gamemode default unless overridden. Changes take effect on the next start.
"""

import argparse
import json
import re
import secrets
import shlex
import stat
import subprocess
import sys
import tempfile
from pathlib import Path

SOCKET = "/run/pylon-host/control.sock"
MOD = re.compile(r"[A-Za-z_][A-Za-z0-9_]{0,95}")
CONFIG = re.compile(r"[A-Za-z_][A-Za-z0-9_]*_[A-Za-z_][A-Za-z0-9_]*\.json")


def request(ssh, mode=None, *, body=None, boundary=None):
    # Pass arbitrary binary content through stdin. Only fixed routes and
    # program-generated metadata go in the remote command.
    endpoint = "http://host/deployments"
    if mode is not None:
        endpoint += "?mode=" + mode
    command = ["curl", "-q", "-sS", "--noproxy", "*", "--max-time", "180",
               "--unix-socket", SOCKET, "--write-out", "\\n%{http_code}", endpoint]
    if body is not None:
        command.extend(["-H", "Content-Type: multipart/form-data; boundary=" + boundary, "--data-binary", "@-"])
    if ssh:
        if not re.fullmatch(r"[a-zA-Z0-9_][a-zA-Z0-9_.@-]*", ssh):
            raise ValueError("Use an SSH host alias or user@host.")
        command = ["ssh", "-T", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes",
                   ssh, shlex.join(command)]
    result = subprocess.run(command, stdin=body or subprocess.DEVNULL,
                            stdout=subprocess.PIPE, timeout=200)
    if result.returncode:
        raise RuntimeError("Host request failed. Check status before trying again.")
    data, _, code = result.stdout.rpartition(b"\n")
    response = json.loads(data)
    if code != b"200":
        raise RuntimeError(response.get("error", "Host rejected request."))
    if not response.get("revision"):
        raise RuntimeError("Missing host revision.")
    return response


def initial_files(save):
    mods, configs = save / "Mods", save / "ModConfigs"
    enabled = mods / "enabled.json"
    if (mods.is_symlink() or configs.is_symlink() or enabled.is_symlink()
            or not enabled.is_file() or enabled.stat().st_size > 1 << 20):
        raise ValueError("Use a save with real mod and config files.")
    names = json.loads(enabled.read_text(encoding="utf-8-sig"))
    if not isinstance(names, list) or not names or not all(isinstance(n, str) and MOD.fullmatch(n) for n in names):
        raise ValueError("Invalid Mods/enabled.json.")
    files = [mods / (n + ".tmod") for n in names]
    prefixes = tuple(n + "_" for n in names)
    files.extend(f for f in sorted(configs.glob("*.json"))
                 if f.name.startswith(prefixes) and CONFIG.fullmatch(f.name))
    return files


def post(ssh, fields, files):
    if len(fields) + len(files) > 100:
        raise ValueError("Too many files for one upload.")
    boundary = secrets.token_hex(24)
    with tempfile.TemporaryFile() as body:
        def part(header):
            body.write(f'--{boundary}\r\nContent-Disposition: form-data; {header}\r\n\r\n'.encode())

        for key, value in fields:
            part(f'name="{key}"')
            body.write(value.encode() + b"\r\n")
        seen = set()
        remaining = 128 << 20
        for path in files:
            name = path.name
            valid = (path.suffix == ".tmod" and MOD.fullmatch(path.stem)) or CONFIG.fullmatch(name)
            if not valid or len(name) > 160 or name.lower() in seen:
                raise ValueError("Choose distinct .tmod and ModName_ConfigName.json files.")
            seen.add(name.lower())
            limit = min(remaining, 1 << 20) if path.suffix == ".json" else remaining
            info = path.lstat()
            if not stat.S_ISREG(info.st_mode) or not 0 < info.st_size <= limit:
                raise ValueError(f"{name} must be a regular file. Limits are 128 MiB total and 1 MiB per JSON.")
            part(f'name="files"; filename="{name}"')
            with path.open("rb") as source:
                data = source.read(info.st_size + 1)
            if len(data) != info.st_size:
                raise ValueError(f"{name} changed while reading it.")
            remaining -= len(data)
            body.write(data)
            body.write(b"\r\n")
        body.write(f"--{boundary}--\r\n".encode())
        body.seek(0)
        return request(ssh, body=body, boundary=boundary)


def summary(view):
    print(f'{view["mode"]}  revision {view["revision"][:12]}')
    for label, package in (("default", view["active"]), ("staged", view.get("staged"))):
        if package:
            print(f'{label} {package["id"][:12]}  {len(package["configs"])} configs')
            for mod in package["mods"]:
                print(f'  {mod["name"]} {mod["version"]}  {mod["hash"][:12]}')
    for row in view["servers"]:
        installed = row.get("installed", {}).get("id", "unknown")
        source = "override" if row.get("override") else "default"
        print(f'{row["id"]}  installed {installed[:12]}  next start {row["assigned"]["id"][:12]} ({source})')


def deployment_action(view, args):
    if args.targets:
        servers = {row["id"] for row in view["servers"]}
        if len(set(args.targets)) != len(args.targets) or not servers.issuperset(args.targets):
            raise ValueError("Choose distinct servers of the selected gamemode.")
        return "override" if view.get("staged") else "inherit"
    if args.all and any(row.get("override") for row in view["servers"]):
        raise ValueError("Some servers have overrides. Omit --all to update the default, then use "
                         "--targets SERVER... without a draft to return those servers to the default.")
    if not view.get("staged"):
        raise ValueError("Stage changes before deploying the gamemode default.")
    return "apply"


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    if argv is None:
        argv = sys.argv[1:]
    if any(arg.partition("=")[0] == "--restart" for arg in argv):
        parser.error("--restart is no longer supported. Deployments apply on the next start. No changes were sent.")
    parser.add_argument("--ssh", help="SSH host alias or user@host with controller socket access")
    commands = parser.add_subparsers(dest="action", required=True)
    for name in ("init", "status", "stage", "discard", "deploy"):
        cmd = commands.add_parser(name)
        cmd.add_argument("mode", choices=("adventure", "arenas", "duels"))
        if name in ("stage", "discard", "deploy"):
            cmd.add_argument("--revision", help="Require a revision prefix from status (8+ characters)")
        if name == "init":
            cmd.add_argument("--save", required=True, type=Path)
        elif name == "stage":
            cmd.add_argument("files", nargs="+", type=Path)
        elif name == "deploy":
            cmd.description = "Set the staged package as the gamemode default for the next start. Overrides stay in place."
            pick = cmd.add_mutually_exclusive_group()
            pick.add_argument("--all", action="store_true", help="Update the default only if no servers have overrides")
            pick.add_argument("--targets", nargs="+", metavar="SERVER", default=[],
                              help="Override these servers with the draft, or return them to the default if no draft exists")
    args = parser.parse_args(argv)
    action = args.action
    fields = []
    if args.action == "init":
        files = initial_files(args.save)
    else:
        view = request(args.ssh, args.mode)
        if args.action == "status":
            return summary(view)
        if args.revision is not None and (len(args.revision) < 8 or not view["revision"].startswith(args.revision)):
            raise ValueError("Unexpected revision. Check status before trying again.")
        fields.append(("revision", view["revision"]))
        files = args.files if args.action == "stage" else []
        if args.action == "deploy":
            action = deployment_action(view, args)
            fields.extend(("targets", target) for target in args.targets)
    summary(post(args.ssh, [("mode", args.mode), ("action", action), *fields], files))


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, RuntimeError, subprocess.TimeoutExpired) as exc:
        sys.exit(f"Deployment failed: {exc}")
