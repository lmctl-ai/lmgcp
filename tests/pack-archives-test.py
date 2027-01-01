#!/usr/bin/env python3
"""Hermetic test for scripts/pack-archives.py: archive contents, modes, determinism, and repeat runs."""
import hashlib
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile
import zipfile

ROOT = Path(__file__).resolve().parents[1]
PACKER = ROOT / "scripts" / "pack-archives.py"

with tempfile.TemporaryDirectory() as tmp:
    dist = Path(tmp)
    (dist / "lmgcp-linux-x64").write_bytes(b"#!/bin/sh\necho linux\n")
    (dist / "lmgcp-macos-arm64").write_bytes(b"#!/bin/sh\necho macos\n")
    (dist / "lmgcp-windows-x64.exe").write_bytes(b"MZ-windows-stub")

    first = subprocess.run([sys.executable, "-I", str(PACKER), str(dist)],
                           check=True, capture_output=True, text=True)
    assert first.stdout.splitlines() == [
        "lmgcp-linux-x64.tar.gz",
        "lmgcp-macos-arm64.tar.gz",
        "lmgcp-windows-x64.zip",
    ], first.stdout

    hashes_1 = {p.name: hashlib.sha256(p.read_bytes()).hexdigest() for p in sorted(dist.iterdir())}
    assert set(hashes_1) == {
        "lmgcp-linux-x64", "lmgcp-linux-x64.tar.gz",
        "lmgcp-macos-arm64", "lmgcp-macos-arm64.tar.gz",
        "lmgcp-windows-x64.exe", "lmgcp-windows-x64.zip",
    }

    with tarfile.open(dist / "lmgcp-linux-x64.tar.gz", "r:gz") as tar:
        members = tar.getmembers()
        assert len(members) == 1 and members[0].name == "lmgcp" and members[0].isfile()
        assert members[0].mode == 0o755
        assert tar.extractfile(members[0]).read() == b"#!/bin/sh\necho linux\n"

    with zipfile.ZipFile(dist / "lmgcp-windows-x64.zip") as zf:
        infos = zf.infolist()
        assert len(infos) == 1 and infos[0].filename == "lmgcp.exe"
        assert infos[0].create_system == 3 and (infos[0].external_attr >> 16) == 0o100755
        assert zf.read("lmgcp.exe") == b"MZ-windows-stub"

    second = subprocess.run([sys.executable, "-I", str(PACKER), str(dist)],
                            check=True, capture_output=True, text=True)
    hashes_2 = {p.name: hashlib.sha256(p.read_bytes()).hexdigest() for p in sorted(dist.iterdir())}
    assert second.stdout == first.stdout
    assert hashes_2 == hashes_1
