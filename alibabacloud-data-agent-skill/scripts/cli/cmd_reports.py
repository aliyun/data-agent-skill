"""Reports subcommand to list and download generated files.

Author: Tinker
Created: 2026-03-11
"""

import argparse
import sys
from pathlib import Path

from cli.log_handler import _artifact_name, ensure_private_dir, private_report_target, session_path

from data_agent import (
    DataAgentConfig,
    DataAgentClient,
    FileManager,
)


def _download_report(file_manager: FileManager, report, report_dir: Path) -> Path:
    filename = _artifact_name(report.filename or f"{report.file_id}.bin")
    save_path = report_dir / filename
    with private_report_target(save_path) as staged_path:
        file_manager.download_from_url(report.download_url, staged_path)
    return save_path


def cmd_reports(args: argparse.Namespace) -> None:
    """Handle reports subcommand."""
    session_id = args.session_id
    session_dir = session_path(session_id)
    report_dir = session_dir / "reports"

    print(f"Fetching generated files for session {session_id}...")

    # Initialize components
    config = DataAgentConfig.from_env()
    client = DataAgentClient(config)
    file_manager = FileManager(client)

    total_reports = 0
    categories = ("WebReport", "TextReport", "DefaultArtifact")

    found_files = []

    for category in categories:
        try:
            files = file_manager.list_files(session_id, file_category=category)
            if files:
                found_files.extend([(category, rf) for rf in files])
        except Exception:
            print(f"  Warning: could not list {category} files.", file=sys.stderr)
            continue

    if not found_files:
        print("No report files found for this session.")
        print("Note: Reports are usually generated in pro or ultra modes.")
        return

    ensure_private_dir(report_dir)
    print(f"Downloading files to {report_dir.resolve()}...\n")

    for category, rf in found_files:
        if not rf.download_url:
            print(f"  Skipping a {category} file: no download URL")
            continue

        try:
            save_path = _download_report(file_manager, rf, report_dir)
            print(f"  Saved [{category}] to {save_path.resolve()}")
            total_reports += 1
        except Exception:
            print(f"  Failed to download a {category} file.", file=sys.stderr)

    if total_reports > 0:
        print(f"\nSuccessfully downloaded {total_reports} files.")
