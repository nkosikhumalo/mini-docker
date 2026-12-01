#!/usr/bin/env python3
"""Offline tests for scripts/minidock_ask_build.py turn handling and resilience."""

import io
import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parent))
import minidock_ask_build


class FakeResponse:
    def __init__(self, payload):
        self.payload = json.dumps(payload).encode()

    def __enter__(self):
        return self

    def __exit__(self, *_):
        return False

    def read(self, _limit):
        return self.payload


class AskBuildTurnTests(unittest.TestCase):
    def setUp(self):
        self.profile = {
            "project_name": "frontend",
            "detected_builder": "vite-static",
            "run_command": ["/usr/bin/minidock-web", "--root", "/usr/share/minidock/www", "--listen", "0.0.0.0:8080"],
            "default_port": 8080,
            "available_options": ["build"],
        }

    def test_extracts_fenced_json_and_tolerates_extra_null_keys(self):
        fenced = '```json\n{"kind": "run", "image": "Frontend", "message": "Starting frontend.", "question": null}\n```'

        def opener(_req, timeout=45):
            return FakeResponse({"choices": [{"message": {"content": fenced}}]})

        reply = minidock_ask_build.request_turn(
            [{"role": "user", "content": "run frontend"}],
            "frontend",
            self.profile,
            "/tmp/frontend",
            "dummy",
            opener=opener,
            staged_images=["frontend"],
        )
        self.assertEqual("run", reply["kind"])
        self.assertEqual("frontend", reply["image"])
        self.assertEqual([], reply["command"])
        self.assertIsNone(reply["container_port"])

    def test_matched_image_skips_openrouter_call(self):
        def failing_opener(_req, timeout=45):
            raise AssertionError("OpenRouter should not be called when matched_image is provided")

        reply = minidock_ask_build.request_turn(
            [{"role": "user", "content": "just run the image bro"}],
            "frontend",
            self.profile,
            "/tmp/frontend",
            "dummy",
            opener=failing_opener,
            staged_images=["frontend"],
            matched_image="frontend",
        )
        self.assertEqual("run", reply["kind"])
        self.assertEqual("frontend", reply["image"])

    def test_openrouter_http_200_error_is_surfaced(self):
        def opener(_req, timeout=45):
            return FakeResponse({"error": {"message": "Provider returned error"}})

        with self.assertRaisesRegex(RuntimeError, "Provider returned error"):
            minidock_ask_build.request_turn(
                [{"role": "user", "content": "hello"}],
                "frontend",
                self.profile,
                "/tmp/frontend",
                "dummy",
                opener=opener,
                staged_images=[],
            )

    def test_turn_cli_normalizes_consecutive_assistant_messages_and_long_chats(self):
        with tempfile.TemporaryDirectory() as tmp:
            messages = [
                {"role": "assistant", "content": "Hi"},
                {"role": "user", "content": "build"},
                {"role": "assistant", "content": "Plan"},
                {"role": "user", "content": "yes"},
                {"role": "assistant", "content": "Okay, starting build."},
                {"role": "assistant", "content": "Built and staged image frontend successfully."},
                {"role": "user", "content": "check"},
                {"role": "assistant", "content": "Ready"},
                {"role": "user", "content": "again"},
                {"role": "assistant", "content": "Still ready"},
                {"role": "user", "content": "run frontend"},
            ]
            payload = {"messages": messages, "images": ["frontend"], "matched_image": "frontend"}
            proc = subprocess.run(
                [sys.executable, str(Path(__file__).resolve().parent / "minidock_ask_build.py"), "--turn", tmp, ""],
                input=json.dumps(payload),
                text=True,
                capture_output=True,
                env={"PATH": "", "OPENROUTER_API_KEY": "dummy"},
            )
            self.assertEqual(0, proc.returncode, proc.stderr)
            reply = json.loads(proc.stdout)
            self.assertEqual("run", reply["kind"])
            self.assertEqual("frontend", reply["image"])


if __name__ == "__main__":
    unittest.main()
