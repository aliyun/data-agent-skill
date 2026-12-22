#!/usr/bin/env python3
"""Offline regression checks for the CLI session and output boundaries."""

import io
import json
import os
import stat
import tempfile
import unittest
from contextlib import redirect_stderr, redirect_stdout
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

from cli import streaming, streaming_utils, worker_utils
from cli.cmd_file import _print_generated_files
from cli.cmd_reports import _download_report
from cli.log_handler import (
    StructuredLogHandler,
    UnsafeArtifactError,
    ensure_private_dir,
    open_private_file,
    session_path,
)
from data_agent import SSEEvent


SIGNED_URL = "https://example.invalid/report?Signature=not-for-logs"


def event(event_type, category=None, content=None, checkpoint=None):
    return SSEEvent(event_type=event_type, category=category, content=content,
                    checkpoint=checkpoint, data={}, content_type="json")


def mode(path):
    return stat.S_IMODE(path.stat().st_mode)


class CLIRuntimeTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.addCleanup(os.chdir, Path.cwd())
        os.chdir(directory.name)
        self.addCleanup(streaming.close_structured_logging)
        self.addCleanup(os.umask, os.umask(0))
        env = mock.patch.dict(os.environ)
        env.start()
        self.addCleanup(env.stop)
        os.environ.pop("DATA_AGENT_ASYNC_WORKER", None)
        self.session_dir = session_path("sid")
        self.session = SimpleNamespace(session_id="sid", agent_id="aid", status=SimpleNamespace(value="RUNNING"))

    def test_finalization_writes_only_to_active_logs(self):
        handler = mock.Mock()
        handler.stream_events.return_value = [
            event("content_start", "output_conclusion"),
            event("delta", "output_conclusion", "pending conclusion"),
            event("SSE_FINISH"),
        ]
        with mock.patch.object(streaming, "open", create=True, side_effect=AssertionError("unexpected fallback")):
            with redirect_stdout(io.StringIO()):
                result = streaming._stream_response(handler, self.session, "query", output_dir=self.session_dir)
            streaming.write_to_progress_log("late write after close")
            streaming.write_to_jsonl({"content": "late write after close"})
        self.assertIn("pending conclusion", result[3])
        self.assertIn("pending conclusion", (self.session_dir / "progress.log").read_text())
        for path in self.session_dir.iterdir():
            self.assertNotIn("late write", path.read_text())

    def test_foreground_raw_goes_to_stdout_only(self):
        handler = mock.Mock()
        handler.stream_events.return_value = [event("delta", "llm", SIGNED_URL, 17)]
        with StructuredLogHandler(self.session_dir, log_prefix="process") as process_log:
            with redirect_stdout(io.StringIO()) as stdout:
                got_content, _, failure, result = streaming._stream_response(
                    handler, self.session, "query", output_mode="raw", output_dir=self.session_dir,
                    process_log_handler=process_log,
                )
        self.assertTrue(got_content)
        self.assertIsNone(failure)
        self.assertIn(SIGNED_URL, stdout.getvalue())
        self.assertNotIn(SIGNED_URL, result)
        self.assertEqual((self.session_dir / "checkpoint.txt").read_text(), "17")
        for path in self.session_dir.iterdir():
            self.assertNotIn(SIGNED_URL, path.read_text())
            self.assertEqual(mode(path), 0o600)

    def test_sse_failure_is_safe_in_all_modes(self):
        handler = mock.Mock()
        handler.stream_events.return_value = [event("SSE_FAILURE", SIGNED_URL, json.dumps({"message": SIGNED_URL}))]
        for output in ("summary", "detail", "raw"):
            with self.subTest(output=output):
                with StructuredLogHandler(self.session_dir, log_prefix="process") as process_log:
                    with redirect_stdout(io.StringIO()) as stdout, redirect_stderr(io.StringIO()) as stderr:
                        got_content, need_confirm, failure, result = streaming._stream_response(
                            handler, self.session, "query", output_mode=output, output_dir=self.session_dir,
                            process_log_handler=process_log,
                        )
                self.assertTrue(got_content)
                self.assertFalse(need_confirm)
                self.assertTrue(failure.startswith("SSE stream failed."))
                for sink in (stdout.getvalue(), result, *(p.read_text() for p in self.session_dir.iterdir())):
                    self.assertIn(failure, sink)
                    self.assertNotIn(SIGNED_URL, sink)
                self.assertNotIn(SIGNED_URL, stderr.getvalue())

    def test_worker_uses_summary_without_saving_a_copy_of_argv(self):
        args = SimpleNamespace(output="raw", query="test query")
        with mock.patch.object(worker_utils.subprocess, "Popen", return_value=SimpleNamespace(pid=os.getpid())) as spawn:
            with redirect_stdout(io.StringIO()), redirect_stderr(io.StringIO()) as stderr:
                with self.assertRaises(SystemExit) as start:
                    worker_utils.setup_async_worker(args, self.session)
        self.assertEqual(start.exception.code, 0)
        self.assertIn("--no-async-run", stderr.getvalue())
        self.assertFalse((self.session_dir / "input.json").exists())
        self.assertEqual((self.session_dir / "status.txt").read_text(), "running")
        self.assertEqual(mode(self.session_dir / "worker.pid"), 0o600)
        os.environ.update(spawn.call_args.kwargs["env"])

        handler = mock.Mock()
        handler.stream_events.return_value = [
            event("delta", "llm", SIGNED_URL, 21),
            event("data", "output_conclusion", "safe summary"),
        ]
        manager = mock.Mock()
        manager.create_or_reuse.return_value = self.session

        def execute(handler, session, args):
            return streaming._stream_response(
                handler, session, args.query, output_mode=args.output, output_dir=self.session_dir,
            )[:3]

        with mock.patch.object(streaming_utils, "initialize_components", return_value=(None, None, manager, handler)):
            with self.assertRaises(SystemExit) as finish:
                streaming_utils.run_worker_with_handler(args, query_execution_func=execute)
        self.assertEqual(finish.exception.code, 0)
        self.assertFalse((self.session_dir / "worker.pid").exists())
        self.assertEqual(mode(Path("sessions")), 0o700)
        self.assertEqual(mode(self.session_dir), 0o700)
        self.assertEqual((self.session_dir / "status.txt").read_text(), "completed")
        self.assertEqual(json.loads((self.session_dir / "result.json").read_text())["status"], "completed")
        self.assertIn("safe summary", (self.session_dir / "progress.log").read_text())
        for path in self.session_dir.iterdir():
            self.assertEqual(mode(path), 0o600)
            self.assertNotIn(SIGNED_URL, path.read_text())

    def test_worker_exception_cannot_reach_log_or_result(self):
        os.environ.update(DATA_AGENT_SESSION_ID="sid", DATA_AGENT_AGENT_ID="aid", DATA_AGENT_ASYNC_WORKER="1")
        with mock.patch.object(streaming_utils, "initialize_components", side_effect=RuntimeError(SIGNED_URL)):
            with self.assertRaises(SystemExit) as finish:
                streaming_utils.run_worker_with_handler(SimpleNamespace())
        self.assertEqual(finish.exception.code, 1)
        self.assertEqual((self.session_dir / "status.txt").read_text(), "failed")
        for name in ("progress.log", "result.json"):
            text = (self.session_dir / name).read_text()
            self.assertIn("Worker request failed.", text)
            self.assertNotIn(SIGNED_URL, text)

    def test_owned_legacy_paths_are_hardened_and_unsafe_paths_rejected(self):
        path = self.session_dir
        path.mkdir(parents=True, mode=0o755)
        path.parent.chmod(0o777)
        log = path / "progress.log"
        log.write_text("legacy\n")
        log.chmod(0o644)
        with open_private_file(log, "a") as f:
            f.write("new\n")
        self.assertEqual(log.read_text(), "legacy\nnew\n")
        self.assertEqual(mode(path.parent), 0o700)
        self.assertEqual(mode(path), 0o700)
        self.assertEqual(mode(log), 0o600)

        unrelated = Path.cwd() / "unrelated.txt"
        unrelated.write_text("keep")
        unrelated.chmod(0o644)
        (path / "result.json").symlink_to(unrelated)
        os.link(unrelated, path / "process.log")
        (path.parent / "linked").symlink_to(Path.cwd(), target_is_directory=True)
        for name in ("result.json", "process.log"):
            with self.assertRaises(OSError):
                open_private_file(path / name, "w")
        with self.assertRaises(OSError):
            ensure_private_dir(session_path("linked"))
        for invalid_id in ("../sid", "/sid", ".."):
            with self.assertRaises(UnsafeArtifactError):
                session_path(invalid_id)
        self.assertEqual(unrelated.read_text(), "keep")
        self.assertEqual(mode(unrelated), 0o644)

        real_fstat = os.fstat
        for artifact, action in ((path, lambda: ensure_private_dir(path)), (log, lambda: open_private_file(log, "w"))):
            target = artifact.stat()

            def foreign_fstat(fd):
                info = real_fstat(fd)
                if (info.st_dev, info.st_ino) == (target.st_dev, target.st_ino):
                    return SimpleNamespace(st_uid=os.geteuid() + 1, st_mode=info.st_mode, st_nlink=info.st_nlink)
                return info

            with mock.patch.object(os, "fstat", side_effect=foreign_fstat), self.assertRaises(UnsafeArtifactError):
                action()
        self.assertEqual(log.read_text(), "legacy\nnew\n")

    def test_generated_files_are_metadata_only(self):
        manager = mock.Mock()
        manager.list_files.return_value = [SimpleNamespace(filename="report.html", file_type="html", size=123, download_url=SIGNED_URL)]
        with redirect_stdout(io.StringIO()) as stdout, redirect_stderr(io.StringIO()) as stderr:
            _print_generated_files(manager, "sid")
            manager.list_files.side_effect = RuntimeError(SIGNED_URL)
            _print_generated_files(manager, "sid")
        self.assertIn("report.html (html, 123 bytes)", stdout.getvalue())
        self.assertIn("Failed to get generated file metadata", stderr.getvalue())
        self.assertNotIn(SIGNED_URL, stdout.getvalue() + stderr.getvalue())

    def test_report_staging_is_private_and_preserves_previous_download_on_failure(self):
        reports = self.session_dir / "reports"
        report = SimpleNamespace(filename="report.html", file_id="file", download_url=SIGNED_URL)

        def download(url, target):
            self.assertEqual(url, SIGNED_URL)
            self.assertEqual(mode(Path(target)), 0o600)
            Path(target).write_text("report content")

        manager = mock.Mock()
        manager.download_from_url.side_effect = download
        saved = _download_report(manager, report, reports)
        self.assertEqual(saved.read_text(), "report content")
        self.assertEqual(mode(saved), 0o600)
        self.assertEqual(mode(reports), 0o700)

        def fail_download(url, target):
            Path(target).write_text("incomplete")
            raise RuntimeError(SIGNED_URL)

        manager.download_from_url.side_effect = fail_download
        with self.assertRaises(RuntimeError):
            _download_report(manager, report, reports)
        self.assertEqual(saved.read_text(), "report content")
        self.assertEqual(list(reports.iterdir()), [saved])

        (reports / "alias.html").symlink_to(saved.name)
        manager.reset_mock()
        for filename in ("../outside.html", "alias.html"):
            report.filename = filename
            with self.assertRaises(OSError):
                _download_report(manager, report, reports)
        manager.download_from_url.assert_not_called()
        self.assertEqual(saved.read_text(), "report content")


if __name__ == "__main__":
    unittest.main()
