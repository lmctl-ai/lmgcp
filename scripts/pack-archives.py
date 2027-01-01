#!/usr/bin/env python3
"""Packs each release program in DIST into an archive beside it, for installers that take archives only.

lmgcp-linux-x64 -> lmgcp-linux-x64.tar.gz holding "lmgcp"; lmgcp-windows-x64.exe -> lmgcp-windows-x64.zip holding
"lmgcp.exe". The bare files stay. The same input gives the same archive. Run before SHA256SUMS is written.
"""
import gzip
import io
import sys
import tarfile
import zipfile
from pathlib import Path

FIXED = 315532800  # 1980-01-01, the earliest time a zip can hold


def pack(path: Path) -> Path:
    data = path.read_bytes()
    if path.suffix == ".exe":
        out = path.with_suffix(".zip")
        info = zipfile.ZipInfo("lmgcp.exe", (1980, 1, 1, 0, 0, 0))
        info.compress_type = zipfile.ZIP_DEFLATED
        info.external_attr = 0o755 << 16
        with zipfile.ZipFile(out, "w") as z:
            z.writestr(info, data, compresslevel=9)
        return out
    out = path.with_name(path.name + ".tar.gz")
    info = tarfile.TarInfo("lmgcp")
    info.size, info.mode, info.mtime = len(data), 0o755, FIXED
    with open(out, "wb") as raw, gzip.GzipFile(fileobj=raw, mode="wb", mtime=FIXED, filename="") as gz:
        with tarfile.open(fileobj=gz, mode="w", format=tarfile.USTAR_FORMAT) as tar:
            tar.addfile(info, io.BytesIO(data))
    return out


def main() -> int:
    if len(sys.argv) != 2:
        print("usage: pack-archives.py DIST", file=sys.stderr)
        return 2
    programs = sorted(p for p in Path(sys.argv[1]).glob("lmgcp-*") if p.suffix in ("", ".exe") and p.is_file())
    if not programs:
        print("no lmgcp-* programs in " + sys.argv[1], file=sys.stderr)
        return 1
    for p in programs:
        print(pack(p).name)
    return 0


if __name__ == "__main__":
    sys.exit(main())
