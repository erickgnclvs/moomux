"""Smoke-test the installed moomux.service as a separate, isolated user unit."""

import json
import os
from pathlib import Path
import socket
import subprocess
import tempfile
import time
import uuid


def run(*args, **kwargs):
    return subprocess.check_output(args, text=True, **kwargs).strip()


def call(path, method, **args):
    with socket.socket(socket.AF_UNIX) as client:
        client.settimeout(30)
        client.connect(str(path))
        client.sendall((json.dumps({"method": method, "args": args}) + "\n").encode())
        with client.makefile() as response:
            reply = json.loads(response.readline())
    if reply.get("err"):
        raise RuntimeError(reply["err"])
    return reply["result"]


def sessions(path):
    for _ in range(100):
        try:
            return call(path, "Sessions").get("sessions", [])
        except (FileNotFoundError, ConnectionRefusedError):
            time.sleep(0.1)
    raise RuntimeError(f"service did not listen on {path}")


def main():
    unit_dirs = Path(os.environ["XDG_RUNTIME_DIR"]) / "systemd/user"
    unit_dirs.mkdir(parents=True, exist_ok=True)
    unit = unit_dirs / f"moomux-package-{uuid.uuid4().hex}.service"
    with tempfile.TemporaryDirectory(prefix="moo-", dir="/tmp") as directory:
        home = Path(directory)
        repo = home / "repo"
        config = home / ".config/moomux"
        config.mkdir(parents=True)
        (home / ".local/bin").mkdir(parents=True)
        agent = home / ".local/bin/claude"
        agent.write_text("#!/bin/sh\nexec sleep 600\n")
        agent.chmod(0o755)
        tmux_socket = home / "tmux.sock"
        tmux_wrapper = agent.with_name("tmux")
        tmux_wrapper.write_text(f'#!/bin/sh\nexec /usr/bin/tmux -S "{tmux_socket}" "$@"\n')
        tmux_wrapper.chmod(0o755)
        tmux = ("/usr/bin/tmux", "-S", str(tmux_socket))
        run("git", "init", "-b", "main", str(repo))
        run("git", "-C", str(repo), "-c", "user.name=Smoke", "-c",
            "user.email=smoke@example.org", "commit", "--allow-empty", "-m", "Init")
        (config / "config.toml").write_text(
            f'[projects.smoke]\nrepo = "{repo}"\nbase_branch = "main"\n'
        )
        env = os.environ.copy()
        env.pop("TMUX", None)
        env.pop("TMUX_PANE", None)
        path = home / ".local/share/moomux/moomux.sock"
        installed = Path("/usr/lib/systemd/user/moomux.service").read_text()
        unit.write_text(installed + "\n[Service]\n"
                        f'Environment="HOME={home}" "XDG_CONFIG_HOME={home / ".config"}" '
                        f'"PATH={agent.parent}:/usr/bin:/bin"\n'
                        'UnsetEnvironment=TMUX TMUX_PANE\n')
        name = None
        try:
            run("systemctl", "--user", "daemon-reload")
            run("systemctl", "--user", "start", unit.name)
            sessions(path)
            session = call(path, "CreateSession", req={
                "name": "package-smoke", "project": "smoke", "agent": "claude",
            })["session"]
            name = session["tmux_session"]
            target = f"={name}"
            panes = run(*tmux, "list-panes", "-t", f"{target}:", "-F",
                        "#{pane_pid}", env=env)
            assert panes, "tmux did not report any pane PIDs"
            run("systemctl", "--user", "restart", unit.name)
            assert any(row["id"] == session["id"] for row in sessions(path))
            assert run(*tmux, "list-panes", "-t", f"{target}:", "-F",
                       "#{pane_pid}", env=env) == panes, "tmux panes were replaced"
            assert Path(session["worktree_path"]).is_dir()
            call(path, "KillTmux", id=session["id"])
            assert subprocess.run([*tmux, "has-session", "-t", target], env=env,
                                  capture_output=True).returncode != 0
            call(path, "EnsureTmux", id=session["id"])
            run(*tmux, "has-session", "-t", target, env=env)
            print("Package service, restart, park and reopen passed.")
        finally:
            if name:
                subprocess.run([*tmux, "kill-session", "-t", f"={name}"], env=env,
                               capture_output=True)
            subprocess.run(["systemctl", "--user", "stop", unit.name])
            unit.unlink()
            run("systemctl", "--user", "daemon-reload")


if __name__ == "__main__":
    main()
