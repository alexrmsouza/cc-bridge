"""Opt-in, real Windows CCD smoke test and resource measurement; requires Python 3.10+."""
import argparse
import concurrent.futures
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


class Bridge:
    def __init__(self, executable, name, config):
        self.executable, self.name, self.config = executable, name, config

    def __enter__(self):
        self.token = secrets.token_hex(32)
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            port = sock.getsockname()[1]
        self.base = f"http://127.0.0.1:{port}"
        # Keep the test's audit log and callback address apart from a real bridge's.
        self.state = tempfile.TemporaryDirectory(ignore_cleanup_errors=True)
        self.proc = subprocess.Popen(
            [str(self.executable), "--listen", f"127.0.0.1:{port}", "--allow", self.name,
             "--config-dir", str(self.config), "--state-dir", self.state.name, "--transcript"],
            env=dict(os.environ, CC_BRIDGE_TOKEN=self.token),
            stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
            creationflags=subprocess.CREATE_NEW_PROCESS_GROUP,
        )
        try:
            self.wait(lambda: self.api("/health"), 10)
            sessions = self.api("/sessions")
            if len(sessions) != 1:
                raise RuntimeError("Exactly one allowed live session is required")
            self.session = sessions[0]
            self.path = "/sessions/" + self.session["id"]
            return self
        except BaseException:
            self.close()
            raise

    def __exit__(self, *_):
        self.close()

    def close(self):
        if self.proc.poll() is None:
            try:
                self.proc.send_signal(signal.CTRL_BREAK_EVENT)
                self.proc.wait(7)
            except (OSError, subprocess.TimeoutExpired):
                self.proc.terminate()
                self.proc.wait(5)
        for key in (self.config / "sessions").glob(f"{self.proc.pid}.*.key"):
            key.unlink(missing_ok=True)
        self.state.cleanup()
        print("Bridge exit:", self.proc.returncode, self.proc.stdout.read().decode(errors="replace").strip(), flush=True)

    def api(self, path, body=None, token=None, method=None):
        request = urllib.request.Request(
            self.base + path,
            data=None if body is None else json.dumps(body).encode(),
            headers={"Authorization": "Bearer " + (self.token if token is None else token),
                     "Content-Type": "application/json"}, method=method,
        )
        with urllib.request.urlopen(request, timeout=10) as response:
            return json.loads(response.read())

    def wait(self, check, seconds=45):
        deadline = time.monotonic() + seconds
        while time.monotonic() < deadline:
            try:
                result = check()
                if result:
                    return result
            except (OSError, urllib.error.URLError):
                if self.proc.poll() is not None:
                    raise RuntimeError("Bridge stopped unexpectedly")
            time.sleep(0.4)
        raise TimeoutError("Condition timed out")

    def measure(self, seconds):
        return subprocess.Popen(
            ["powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File",
             str(ROOT / "scripts/measure-resources.ps1"), "-ProcessId", str(self.proc.pid),
             "-DurationSeconds", str(seconds)],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
            creationflags=subprocess.CREATE_NO_WINDOW,
        )

    def status(self):
        return self.api(self.path)["status"]

    def send(self, text, message_id=None):
        return self.api(self.path + "/messages", {"message": text, "message_id": message_id or str(uuid.uuid4())})

    def events(self):
        return self.api(self.path + "/messages")

    def http_code(self, path, body=None, token=None):
        try:
            self.api(path, body, token)
            return 200
        except urllib.error.HTTPError as exc:
            return exc.code


def measurement(process):
    out, err = process.communicate(timeout=75)
    if process.returncode:
        raise RuntimeError(err)
    return json.loads(out[out.index("{"):])


def record(report, destination):
    destination.parent.mkdir(parents=True, exist_ok=True)
    destination.write_text(json.dumps(report, indent=2), encoding="utf-8")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--session", required=True, help="Explicit live session name or ID; the session must be idle")
    parser.add_argument("--exe", type=Path, default=ROOT / "dist/cc-bridge.exe")
    parser.add_argument("--config-dir", type=Path, default=Path(os.getenv("CLAUDE_CONFIG_DIR", Path.home() / ".claude")))
    parser.add_argument("--output", type=Path, default=ROOT / "dist/windows-validation.json")
    args = parser.parse_args()
    if os.name != "nt":
        parser.error("This test requires native Windows")
    report = {}
    with Bridge(args.exe, args.session, args.config_dir) as bridge:
        report["idle"] = measurement(bridge.measure(12))
        record(report, args.output)
        print("Idle measurement:", json.dumps(report["idle"]), flush=True)
    with Bridge(args.exe, args.session, args.config_dir) as bridge:
        if bridge.status() != "idle":
            raise RuntimeError("The selected session is already busy")
        report["session"] = {key: bridge.session[key] for key in ("id", "pid", "version", "entrypoint")}
        report["negative_controls"] = {
            "unauthorized": bridge.http_code("/sessions", token="wrong"),
            "unavailable": bridge.http_code("/sessions/00000000-0000-4000-a000-000000000000"),
            "command_field": bridge.http_code(bridge.path + "/messages", {"command": "whoami"}),
        }
        assert report["negative_controls"] == {"unauthorized": 401, "unavailable": 404, "command_field": 400}
        sampler = bridge.measure(25)
        time.sleep(2)
        nonce = uuid.uuid4().hex[:8]
        marker = "CC-BRIDGE-REPLY-" + nonce
        reqid = str(uuid.uuid4())
        request = f"Authorized bridge diagnostic. Reply using SendMessage to the reply address. Send exactly cc-bridge-reply:{reqid} on the first line, then {marker} on the second line. Do not use other tools or change files."
        report["native_send"] = bridge.send(request, reqid)
        report["dedup"] = bridge.send(request, reqid)
        reply = bridge.wait(lambda: next((event for event in bridge.events()
                            if event.get("reply_to") == reqid and marker in event.get("text", "")), None))
        assert reply["status"] == "processed" and reply["session_id"] == bridge.session["id"]
        report["callback_processed"] = True
        bridge.wait(lambda: bridge.status() == "idle")
        markers = [f"CC-BRIDGE-LOAD-{nonce}-{i}" for i in range(4)]
        first = bridge.send(f"Authorized concurrency diagnostic. Use only a 10-second sleep without modifying files. Then confirm {markers[0]} and any diagnostic markers received during this turn. No other work.")
        bridge.wait(lambda: bridge.status() == "busy", 10)
        with concurrent.futures.ThreadPoolExecutor(max_workers=3) as pool:
            submissions = list(pool.map(lambda mark: bridge.send(f"Authorized concurrent diagnostic. Include {mark} in your response to the current diagnostic. No additional tools or file changes."), markers[1:]))
        report["concurrent_submissions"] = [first, *submissions]
        def processed():
            text = " ".join(event.get("text", "") for event in bridge.events() if event["type"] == "transcript_assistant")
            return all(mark in text for mark in markers)
        bridge.wait(processed, 48)
        bridge.wait(lambda: bridge.status() == "idle", 20)
        report["all_markers_processed"] = True
        report["load"] = measurement(sampler)
        record(report, args.output)
        print("Load measurement:", json.dumps(report["load"]), flush=True)
        bridge.send(f"Authorized cancellation diagnostic {nonce}. Use only a 30-second sleep without modifying files. Report completion only after the sleep.")
        bridge.wait(lambda: bridge.status() == "busy", 10)
        time.sleep(5)
        if bridge.status() != "busy":
            raise RuntimeError("The diagnostic turn already ended before interruption")
        started = time.monotonic()
        report["interrupt_http"] = bridge.api(bridge.path + "/interrupt", method="POST")
        bridge.wait(lambda: bridge.status() == "idle", 30)
        report["interrupt_elapsed_seconds"] = round(time.monotonic() - started, 3)
        report["same_pid_after_interrupt"] = bridge.api(bridge.path)["pid"] == bridge.session["pid"]
        record(report, args.output)
        print("Interrupt:", report["interrupt_http"], report["interrupt_elapsed_seconds"], "seconds")
        assert report["same_pid_after_interrupt"]
    print("Validation report:", args.output)


if __name__ == "__main__":
    main()
