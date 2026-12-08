#!/usr/bin/python3
"""Read daily.info after native sigtool --info has verified the database.

CVD signatures cover the compressed payload, not its outer 512-byte header.
CLD verification uses the signed .info content. Bind the reported build time
to that authenticated inner header, and reject contradictory outer headers.
No database members are extracted to disk.
"""
from pathlib import Path
import sys
import tarfile


def timestamp(path):
    with path.open("rb") as stream:
        outer = stream.read(512).rstrip(b" \x00\r\n").decode("ascii").split(":")
        if len(outer) != 9 or outer[0] != "ClamAV-VDB":
            raise ValueError("invalid daily header")
        with tarfile.open(fileobj=stream, mode="r|*") as archive:
            expanded = 0
            for count, member in enumerate(archive):
                expanded += member.size
                if count >= 4096 or expanded > 1024 * 1024 * 1024:
                    raise ValueError("daily database exceeds inspection bounds")
                if member.name != "daily.info":
                    continue
                if not member.isfile() or not 0 < member.size <= 256 * 1024:
                    raise ValueError("invalid daily.info member")
                content = archive.extractfile(member).read()
                inner = content.splitlines()[0].decode("ascii").split(":")
                if len(inner) != 9 or inner[:5] + inner[7:] != outer[:5] + outer[7:]:
                    raise ValueError("daily outer time/version differs from the authenticated payload")
                if not inner[8].isdigit() or not 0 < int(inner[8]) < 2**63:
                    raise ValueError("invalid authenticated daily timestamp")
                return int(inner[8])
    raise ValueError("authenticated daily.info is missing")


if __name__ == "__main__":
    try:
        if len(sys.argv) != 2:
            raise ValueError("one native daily database path is required")
        print(timestamp(Path(sys.argv[1])))
    except (OSError, ValueError, UnicodeError, tarfile.TarError) as error:
        raise SystemExit("DATABASE_TIMESTAMP_INVALID: " + str(error)) from error
