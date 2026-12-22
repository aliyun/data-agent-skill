"""Private session artifacts and structured logging for Data Agent."""

import json
import os
import stat
import tempfile
from contextlib import contextmanager
from pathlib import Path
from datetime import datetime
from typing import TextIO, Optional, Dict, Any


class UnsafeArtifactError(PermissionError):
    """A local path is not safe to use for a session artifact."""


def _artifact_name(name: str) -> str:
    if not name or name in (".", "..") or any(c in name for c in ("/", "\\", "\0")):
        raise UnsafeArtifactError("Expected a single filename or session ID.")
    return name


def session_path(session_id: str) -> Path:
    return Path("sessions") / _artifact_name(session_id)


@contextmanager
def _private_directory(path: Path, *, create: bool = True):
    """Open the CLI-managed tree without following links or trusting foreign owners."""
    if os.name != "posix":
        raise UnsafeArtifactError("Private CLI session artifacts require POSIX storage.")
    parts = path.parts
    if parts and parts[0] == "sessions":
        # Harden the root and every managed descendant. The working directory
        # (or, for a standalone output directory, its parent) is caller-chosen.
        parent, names = Path("."), parts
    else:
        parent, names = path.parent, (path.name,)

    flags = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
    fd = os.open(parent, os.O_RDONLY | os.O_DIRECTORY)
    try:
        for name in names:
            _artifact_name(name)
            if create:
                try:
                    os.mkdir(name, mode=0o700, dir_fd=fd)
                except FileExistsError:
                    pass
            child = os.open(name, flags, dir_fd=fd)
            os.close(fd)
            fd = child
            info = os.fstat(fd)
            if info.st_uid != os.geteuid():
                raise UnsafeArtifactError("Session directory belongs to another user.")
            if stat.S_IMODE(info.st_mode) != 0o700:
                os.fchmod(fd, 0o700)
        yield fd
    finally:
        os.close(fd)


def ensure_private_dir(path: Path) -> Path:
    with _private_directory(path):
        return path


def _check_artifact(info):
    if not stat.S_ISREG(info.st_mode) or info.st_uid != os.geteuid() or info.st_nlink != 1:
        raise UnsafeArtifactError("Session artifact is not a regular, singly linked file owned by this user.")


def open_private_file(path: Path, mode: str):
    """Open a managed artifact, validating ownership before writes or truncation."""
    if mode not in ("r", "w", "wb", "a"):
        raise ValueError("Unsupported session artifact file mode")
    access = mode[0]
    name = _artifact_name(path.name)
    flags = os.O_NOFOLLOW | os.O_NONBLOCK
    flags |= os.O_RDONLY if access == "r" else os.O_WRONLY | os.O_CREAT
    if access == "a":
        flags |= os.O_APPEND

    with _private_directory(path.parent, create=access != "r") as directory:
        try:
            _check_artifact(os.stat(name, dir_fd=directory, follow_symlinks=False))
        except FileNotFoundError:
            if access == "r":
                raise
        fd = os.open(name, flags, 0o600, dir_fd=directory)
        try:
            info = os.fstat(fd)
            _check_artifact(info)
            if stat.S_IMODE(info.st_mode) != 0o600:
                os.fchmod(fd, 0o600)
            if access == "w":
                os.ftruncate(fd, 0)
            return os.fdopen(fd, mode, encoding=None if "b" in mode else "utf-8")
        except BaseException:
            os.close(fd)
            raise


@contextmanager
def private_report_target(path: Path):
    """Stage an SDK download in a private file and publish only on success."""
    name = _artifact_name(path.name)
    with _private_directory(path.parent) as directory:
        try:
            _check_artifact(os.stat(name, dir_fd=directory, follow_symlinks=False))
        except FileNotFoundError:
            pass

        fd, temp_path = tempfile.mkstemp(prefix=".report-", dir=path.parent)
        temp_name = Path(temp_path).name
        try:
            try:
                os.fchmod(fd, 0o600)
            finally:
                os.close(fd)
            yield temp_path
            os.replace(temp_name, name, src_dir_fd=directory, dst_dir_fd=directory)
        finally:
            try:
                os.unlink(temp_name, dir_fd=directory)
            except FileNotFoundError:
                pass


class StructuredLogHandler:
    """Handles logging to plain text and JSONL files."""

    def __init__(self, session_dir: Path, log_prefix: str = "progress"):
        """Initialize the log handler.

        Args:
            session_dir: Directory for the session where logs will be stored.
            log_prefix: Prefix for log files (e.g., "progress" for progress.log, or "process" for process.log)
        """
        self.session_dir = session_dir
        self.log_prefix = log_prefix
        self.progress_log_path = session_dir / f"{log_prefix}.log"
        self.progress_jsonl_path = session_dir / f"{log_prefix}.jsonl"

        self.progress_log_file: Optional[TextIO] = None
        self.progress_jsonl_file: Optional[TextIO] = None

    def __enter__(self):
        """Enter context manager, opening log file."""
        self.progress_log_file = open_private_file(self.progress_log_path, "w")
        try:
            self.progress_jsonl_file = open_private_file(self.progress_jsonl_path, "w")
        except BaseException:
            self.close()
            raise
        return self

    def __exit__(self, exc_type, exc_val, exc_tb):
        """Exit context manager, closing log file."""
        self.close()

    def write_log(self, text: str):
        """Write text to the plain log file (e.g., progress.log or process.log).

        Args:
            text: Text to write to the plain text log.
        """
        if self.progress_log_file:
            self.progress_log_file.write(text)
            self.progress_log_file.flush()  # Ensure immediate write

    def write_jsonl(self, data: Dict[str, Any]):
        """Write structured data to the JSONL file.

        Args:
            data: Dictionary containing structured log data.
        """
        if self.progress_jsonl_file:
            log_data = dict(data)
            log_data.setdefault("timestamp", datetime.now().isoformat())
            self.progress_jsonl_file.write(json.dumps(log_data, ensure_ascii=False) + "\n")
            self.progress_jsonl_file.flush()

    def write_both(self, text: str, data: Optional[Dict[str, Any]] = None):
        """Write to both plain text and JSONL logs.

        Args:
            text: Text to write to the plain text log.
            data: Optional structured data for the JSONL log.
        """
        self.write_log(text)
        self.write_jsonl(data or {"type": "log", "message": text.rstrip("\n")})

    def close(self):
        """Close open log file handles."""
        if self.progress_log_file:
            self.progress_log_file.close()
            self.progress_log_file = None
        if self.progress_jsonl_file:
            self.progress_jsonl_file.close()
            self.progress_jsonl_file = None
