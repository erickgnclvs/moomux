"""Run python3 scripts/check-codex-history.py with the Codex CLI on PATH.

Exercise thread/read and thread/turns/list against two synthetic threads.
The child gets a temporary HOME and CODEX_HOME, with no inherited credentials.
It never starts a turn, attaches to a session or requests the latest thread.
"""

import asyncio
from contextlib import asynccontextmanager
import json
import os
from pathlib import Path
import tempfile


PINNED = "019a1234-0000-7000-8000-000000000111"
NEIGHBOR = "019a1234-0000-7000-8000-000000000222"


def transcript(home, cwd, thread, minute, turns):
    stamp = f"2025-11-01T14:{minute:02}:00"
    folder = home / "sessions/2025/11/01"
    folder.mkdir(parents=True, exist_ok=True)
    path = folder / f"rollout-{stamp.replace(':', '-')}-{thread}.jsonl"
    with path.open("w", encoding="utf-8") as log:
        def record(kind, **fields):
            line = dict(timestamp=stamp + ".000Z", type=kind, payload=fields)
            print(json.dumps(line), file=log)

        record("session_meta", id=thread, timestamp=stamp + ".000Z", cwd=str(cwd),
               originator="codex_cli_rs", cli_version="0.100.0", source="cli",
               model_provider="openai")
        for i, (ask, answer) in enumerate(turns):
            turn = thread[:-1] + str(4 + i)
            start = 1762005600 + minute * 60 + i
            record("event_msg", type="task_started", turn_id=turn, started_at=start,
                   collaboration_mode_kind="default")
            record("event_msg", type="user_message", message=ask, images=[],
                   local_images=[], text_elements=[])
            record("event_msg", type="agent_message", message=answer, phase="final_answer")
            record("event_msg", type="task_complete", turn_id=turn,
                   last_agent_message=answer, completed_at=start)


class Refused(Exception):
    """No usable pin, or the app server rejected a read."""


@asynccontextmanager
async def server(home, cwd):
    env = {
        "HOME": str(home.parent), "CODEX_HOME": str(home),
        "PATH": os.environ["PATH"], "DISABLE_AUTOUPDATER": "1",
    }
    proc = await asyncio.create_subprocess_exec(
        "codex", "app-server", "--stdio", "-c", "check_for_update_on_startup=false",
        stdin=asyncio.subprocess.PIPE, stdout=asyncio.subprocess.PIPE,
        cwd=cwd, env=env,
    )
    calls = []

    async def call(method, **params):
        if method not in ("initialize", "initialized", "thread/read", "thread/turns/list"):
            raise AssertionError(f"Unexpected method {method}")
        request = dict(method=method, params=params)
        if method != "initialized":
            calls.append(method)
            request["id"] = len(calls)
        proc.stdin.write((json.dumps(request) + "\n").encode())
        await proc.stdin.drain()
        if method == "initialized":
            return
        while line := await proc.stdout.readline():
            response = json.loads(line)
            if response.get("id") != request["id"] or "method" in response:
                continue
            if "error" in response:
                raise Refused(response["error"]["message"])
            return response["result"]
        raise RuntimeError("Codex app server disconnected")

    try:
        await call("initialize", clientInfo={"name": "moomux_history_check", "version": "1"},
                   capabilities={"experimentalApi": True})
        await call("initialized")
        yield call, calls
    finally:
        proc.stdin.close()
        try:
            await asyncio.wait_for(proc.wait(), 3)
        except asyncio.TimeoutError:
            proc.kill()
            await proc.wait()


async def read(ref, cwd, call):
    thread_id = ref.get("id")
    if ref.get("agent") != "codex" or not thread_id:
        raise Refused("No pinned Codex thread")
    result = await call("thread/read", threadId=thread_id, includeTurns=False)
    thread = result["thread"]
    if thread["id"] != thread_id or Path(thread["cwd"]).resolve() != cwd.resolve():
        raise Refused("Thread mismatch")

    messages = []
    cursor = None
    seen = set()
    while True:
        page = await call("thread/turns/list", threadId=thread_id, itemsView="full",
                          limit=1, sortDirection="asc", cursor=cursor)
        for turn in page["data"]:
            for item in turn["items"]:
                if item["type"] == "userMessage":
                    parts = [p["text"] for p in item["content"] if p["type"] == "text"]
                    if parts:
                        messages.append(("user", "\n".join(parts)))
                elif item["type"] == "agentMessage":
                    messages.append(("assistant", item["text"]))
        cursor = page.get("nextCursor")
        if not cursor:
            return messages
        if cursor in seen:
            raise AssertionError("Repeated turn cursor")
        seen.add(cursor)


async def expect_refusal(ref, cwd, call):
    try:
        await read(ref, cwd, call)
    except Refused:
        return
    raise AssertionError("Unexpectedly accepted an unverified thread")


async def check(root):
    home, cwd = root / ".codex", root / "project"
    cwd.mkdir()
    turns = [("Review the retry loop.", "It retries once too often."),
             ("Check the boundary.", "Three attempts pass.")]
    transcript(home, cwd, PINNED, 0, turns)
    transcript(home, cwd, NEIGHBOR, 1, [("Other task", "Other answer")])
    ref = {"agent": "codex", "id": PINNED}

    async def wrong_id(method, **params):
        if method != "thread/read":
            raise AssertionError("Read turns before verifying the thread")
        return {"thread": {"id": NEIGHBOR, "cwd": str(cwd)}}

    async with server(home, cwd) as (call, calls):
        await expect_refusal({"agent": "codex"}, cwd, call)
        await expect_refusal({"agent": "claude", "id": PINNED}, cwd, call)
        if calls != ["initialize"]:
            raise AssertionError("Read without a Codex pin")
        expected = [row for q, a in turns for row in (("user", q), ("assistant", a))]
        if await read(ref, cwd, call) != expected or calls.count("thread/turns/list") < 2:
            raise AssertionError("Expected both pages of the pinned thread in order")
        other = await read({"agent": "codex", "id": NEIGHBOR}, cwd, call)
        if other != [("user", "Other task"), ("assistant", "Other answer")]:
            raise AssertionError("Expected a separate thread in the same directory")
        await expect_refusal(ref, cwd.parent, call)
        await expect_refusal(ref, cwd, wrong_id)
        await expect_refusal({"agent": "codex", "id": PINNED[:-1] + "8"}, cwd, call)
    print("PASS: paged the pinned thread and kept its newer neighbor separate")
    print("PASS: rejected absent pins, other agents, mismatches and missing threads")


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as directory:
        asyncio.run(asyncio.wait_for(check(Path(directory).resolve()), 30))
