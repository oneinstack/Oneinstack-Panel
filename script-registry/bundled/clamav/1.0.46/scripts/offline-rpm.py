#!/usr/bin/python3
"""Resolve only native ClamAV roots from signature-verified local RPMs.

No repository configurations, plugins, remote metadata or key imports into the
system RPM database are used. The resolved transaction itself is inspected and
executed, so a second CLI solver cannot choose a different transaction.
"""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile

import dnf
import rpm


KEYS = {
    "RPM-GPG-KEY-Rocky-9": "3a66e521e7a4abac9768d889c7cd60a8250f59512b275cf576c8a10ff34624c1",
    "RPM-GPG-KEY-EPEL-9": "fcf0eab4f05a1c0de6363ac4b707600a27a9d774e9b491059e59e6921b255a84",
}


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def command(*args):
    return subprocess.check_output(args, stderr=subprocess.STDOUT, text=True,
                                   env={"PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL": "C"})


def digest(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest() if hasattr(hashlib, "file_digest") else hash_stream(stream)


def hash_stream(stream):
    value = hashlib.sha256()
    for block in iter(lambda: stream.read(1024 * 1024), b""):
        value.update(block)
    return value.hexdigest()


def evr(package):
    return (str(package.epoch or 0), package.version, package.release)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("mode", choices=("plan", "install"))
    parser.add_argument("package_root", type=Path)
    parser.add_argument("--runtime", action="append", default=[])
    parser.add_argument("--access", action="append", default=[])
    args = parser.parse_args()
    require(os.geteuid() == 0, "native offline solver requires root")
    require(args.runtime, "native runtime roots are required")
    require(command("rpm", "--eval", "%{_arch}").strip() == "x86_64", "unqualified native architecture")
    files = sorted(args.package_root.glob("*.rpm"))
    require(files, "local RPM closure is missing")
    with tempfile.TemporaryDirectory(prefix="oneinstack-clamav-offline-") as temporary:
        work = Path(temporary)
        database = work / "rpmdb"
        database.mkdir(mode=0o700)
        if Path("/sys/fs/selinux/enforce").exists():
            # rpm transitions to its native SELinux domain even when invoked
            # by an unconfined administrator. Label only this owned new DB.
            command("chcon", "--reference=/var/lib/rpm", str(work), str(database))
        command("rpm", "--dbpath", str(database), "--initdb")
        for name, expected in KEYS.items():
            key = Path(__file__).parent / "keys" / name
            require(key.is_file() and not key.is_symlink() and digest(key) == expected,
                    "pinned native signing key checksum mismatch: " + name)
            command("rpm", "--dbpath", str(database), "--import", str(key))
        staged = []
        for number, source in enumerate(files):
            require(source.is_file() and not source.is_symlink(), "RPM must be a regular local file")
            target = work / (str(number) + ".rpm")
            shutil.copyfile(source, target)
            check = command("rpm", "--dbpath", str(database), "--checksig", "--verbose", str(target))
            require(re.search(r"Signature.*: OK", check) and not re.search(r"NOKEY|NOT OK|BAD|NOTTRUSTED", check),
                    "native RPM signature is absent or untrusted: " + source.name)
            staged.append(str(target))
        with dnf.Base() as base:
            # Deliberately never read_all_repos(), conf.read(), or init_plugins().
            base.conf.cachedir = str(work / "cache")
            base.conf.reposdir = []
            base.conf.plugins = False
            base.conf.install_weak_deps = False
            base.conf.obsoletes = False
            base.conf.best = True
            base.conf.substitutions["releasever"] = "9"
            base.fill_sack(load_available_repos=False)
            packages = base.add_remote_rpms(staged, strict=True)
            require(not list(base.repos.iter_enabled()), "remote repositories must remain absent")
            for package in packages:
                require(package.arch in ("x86_64", "noarch"), "foreign package architecture")
                if package.name in args.runtime or package.name.startswith("clamav") or package.name == "clamd":
                    signature = command("rpm", "-qp", "--qf", "%{RSAHEADER:pgpsig}|%{SIGPGP:pgpsig}", package.localPkg())
                    require("key id 8a3872bf3228467c" in signature.lower(), "ClamAV requires the pinned EPEL9 signer")
            for name in args.runtime + args.access:
                installed = list(base.sack.query().installed().filter(name=name))
                if name in args.access and installed:
                    continue
                candidates = [package for package in packages if package.name == name]
                require(len(candidates) == 1, "required root must have exactly one native version: " + name)
                candidate = candidates[0]
                for old in installed:
                    require(rpm.labelCompare(evr(candidate), evr(old)) >= 0, "refusing root downgrade: " + name)
                base.package_install(candidate, strict=True)
            base.resolve(allow_erasing=False)
            new = list(base.transaction.install_set)
            removed = list(base.transaction.remove_set)
            for old in removed:
                replacements = [package for package in new if (package.name, package.arch) == (old.name, old.arch)]
                require(len(replacements) == 1 and rpm.labelCompare(evr(replacements[0]), evr(old)) >= 0,
                        "refusing dependency removal, replacement or downgrade: " + str(old))
            for package in new:
                require(package.localPkg() in staged, "transaction payload must come from the verified local closure")
            print(json.dumps({"mode": args.mode, "install": sorted(map(str, new)),
                              "replace": sorted(map(str, removed)), "remoteRepositories": [],
                              "signedLocalPackages": len(packages)}, sort_keys=True), flush=True)
            if args.mode == "install" and new:
                base.do_transaction()


if __name__ == "__main__":
    try:
        main()
    except (RuntimeError, subprocess.CalledProcessError, dnf.exceptions.Error) as error:
        detail = getattr(error, "output", "")
        raise SystemExit("OFFLINE_NATIVE_TRANSACTION_REFUSED: " + str(error) + ("\n" + detail if detail else "")) from error
