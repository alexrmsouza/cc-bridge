"""Opt-in Windows smoke test of the stateless API using the installed Claude CLI."""
import argparse
import json
import os
from pathlib import Path
import secrets
import signal
import socket
import subprocess
import tempfile
import time
import urllib.error
import urllib.request
import uuid

ROOT = Path(__file__).resolve().parents[1]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--exe", type=Path, default=ROOT / "dist/cc-bridge.exe")
    parser.add_argument("--config-dir", type=Path, default=Path(os.getenv("CLAUDE_CONFIG_DIR", Path.home() / ".claude")))
    parser.add_argument("--claude-executable", type=Path)
    parser.add_argument("--model", default="haiku")
    parser.add_argument("--expect-auth-error", action="store_true", help="Validate expired/missing authentication without expecting a model response")
    parser.add_argument("--output", type=Path, default=ROOT / "dist/stateless-validation.json")
    args = parser.parse_args()
    if os.name != "nt":
        parser.error("This test requires native Windows")
    token = secrets.token_hex(32)
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    base = f"http://127.0.0.1:{port}"

    def request(path, body=None, bearer=token):
        req = urllib.request.Request(base + path, data=None if body is None else json.dumps(body).encode(),
                                     headers={"Authorization": "Bearer " + bearer, "Content-Type": "application/json"})
        with urllib.request.urlopen(req, timeout=8) as response:
            return response.status, json.loads(response.read())

    def code(path, body=None, bearer=token):
        try:
            return request(path, body, bearer)[0]
        except urllib.error.HTTPError as error:
            return error.code

    def wait(check, process, seconds=60):
        deadline = time.monotonic() + seconds
        while time.monotonic() < deadline:
            if process.poll() is not None:
                raise RuntimeError("Bridge exited unexpectedly")
            try:
                result = check()
                if result:
                    return result
            except urllib.error.URLError:
                pass
            time.sleep(0.3)
        raise TimeoutError("Stateless validation timed out")

    with tempfile.TemporaryDirectory(prefix="cc-bridge-stateless-") as tmp:
        workspace = Path(tmp)
        config = workspace / "bridge.toml"
        executable_setting = "" if args.claude_executable is None else f"executable = {json.dumps(str(args.claude_executable.resolve()))}\n"
        config.write_text(f"""[server]
port = {port}
[runs]
max_concurrent = 1
{executable_setting}[runs.profiles.smoke]
workdir = {json.dumps(str(workspace))}
model = {json.dumps(args.model)}
tools = []
allowed_tools = []
permission_mode = "default"
max_turns = 1
timeout_seconds = 60
""", encoding="utf-8")
        proc = subprocess.Popen([str(args.exe.resolve()), "--config", str(config), "--config-dir", str(args.config_dir.resolve()),
                                 "--state-dir", str(config.parent / "state")],
                                env=dict(os.environ, CC_BRIDGE_TOKEN=token), stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                                creationflags=subprocess.CREATE_NEW_PROCESS_GROUP)
        report = {}
        try:
            wait(lambda: request("/health")[1], proc, 10)
            _, profiles = request("/profiles")
            assert len(profiles) == 1 and profiles[0]["name"] == "smoke", profiles
            assert request("/sessions")[1] == [], "Stateless-only mode exposed sessions"
            report["negative_controls"] = {
                "unauthorized": code("/profiles", bearer="invalid"),
                "unknown_profile": code("/runs", {"profile": "unknown", "message": "test"}),
                "command_override": code("/runs", {"profile": "smoke", "message": "test", "command": "whoami"}),
            }
            assert report["negative_controls"] == {"unauthorized": 401, "unknown_profile": 404, "command_override": 400}
            runs = []
            for _ in range(2 if not args.expect_auth_error else 1):
                marker = "CC-BRIDGE-STATELESS-" + uuid.uuid4().hex[:8]
                status, started = request("/runs", {"profile": "smoke", "message": f"Reply with exactly {marker}. Do not use tools."})
                assert status == 202 and started["id"]
                def terminal():
                    current = request("/runs/" + started["id"])[1]
                    return current if current["status"] not in ("running", "queued", "canceling") else None
                finished = wait(terminal, proc, 70)
                result = finished.get("result") or {}
                if isinstance(result, str):
                    try:
                        result = json.loads(result)
                    except ValueError:
                        result = {"result": result}
                session_id = result.get("session_id") if isinstance(result, dict) else None
                if session_id and (args.config_dir / "projects").exists():
                    assert not any((args.config_dir / "projects").rglob(f"{session_id}.jsonl")), "Conversation persisted unexpectedly"
                combined = json.dumps(finished).lower()
                if args.expect_auth_error:
                    assert finished["status"] == "failed" and any(word in combined for word in ("authenticate", "authentication", "login", "oauth")), finished
                else:
                    assert finished["status"] == "succeeded" and marker in json.dumps(finished), finished
                    assert session_id, "Missing independent session ID in CLI JSON"
                runs.append({"id": finished["id"], "status": finished["status"], "exit_code": finished.get("exit_code"),
                             "session_id": session_id, "transcript_absent": bool(session_id), "expected_auth_error": args.expect_auth_error})
                print("Native CLI run:", runs[-1], flush=True)
            if len(runs) == 2:
                assert runs[0]["id"] != runs[1]["id"] and runs[0]["session_id"] != runs[1]["session_id"]
            assert len(request("/runs")[1]) == len(runs)
            report["runs"] = runs
            args.output.parent.mkdir(parents=True, exist_ok=True)
            args.output.write_text(json.dumps(report, indent=2), encoding="utf-8")
        finally:
            if proc.poll() is None:
                try:
                    proc.send_signal(signal.CTRL_BREAK_EVENT)
                    proc.wait(8)
                except (OSError, subprocess.TimeoutExpired):
                    proc.terminate()
                    proc.wait(5)
            print("Bridge exit:", proc.returncode, flush=True)
    print("Validation report:", args.output)


if __name__ == "__main__":
    main()
