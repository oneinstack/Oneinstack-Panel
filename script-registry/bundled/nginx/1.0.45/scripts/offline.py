#!/usr/bin/python3
"""Validate typed Nginx inputs and execute a native, local-only RPM transaction."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import platform
import re
import shutil
import subprocess
import tempfile

KEY_SHA256 = "3a66e521e7a4abac9768d889c7cd60a8250f59512b275cf576c8a10ff34624c1"
KEY_FINGERPRINT = "21CB256AE16FC54C6E652949702D426D350D275D"
ROOTS = (("acl",), ("gcc",), ("gcc-c++",), ("make",), ("ca-certificates",),
         ("curl-minimal", "curl"), ("gnupg2-minimal", "gnupg2"), ("iproute",),
         ("pcre2-devel",), ("openssl-devel",), ("perl-interpreter",), ("tar",),
         ("gzip",), ("util-linux",), ("zlib-devel",))
SAFE_PATH = re.compile(r"[A-Za-z0-9_.+~/-]+\Z")


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def digest(path):
    value = hashlib.sha256()
    with path.open("rb") as stream:
        for block in iter(lambda: stream.read(1024 * 1024), b""):
            value.update(block)
    return value.hexdigest()


def command(*args):
    return subprocess.check_output(args, text=True, stderr=subprocess.STDOUT,
                                   env={"PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL": "C"})


def native_profile():
    release = {}
    for line in Path("/etc/os-release").read_text().splitlines():
        if "=" in line and not line.startswith("#"):
            key, value = line.split("=", 1)
            release[key] = value.strip('"\'')
    require(platform.system() == "Linux" and platform.machine() == "x86_64" and
            (release.get("ID"), release.get("VERSION_ID")) == ("rocky", "9.9"),
            "native signed offline transaction is not qualified for this host")
    require(os.geteuid() == 0, "native offline verification requires root")


def inventory(bundle, expected):
    require(bundle.is_dir() and not bundle.is_symlink(), "Bundle root must be a regular directory")
    rows = {}
    for line in (bundle / "files.sha256").read_text().splitlines():
        match = re.fullmatch(r"([0-9a-f]{64})  ([^\n]+)", line)
        require(match is not None, "invalid checksum inventory record")
        checksum, relative = match.groups()
        require(SAFE_PATH.fullmatch(relative) and not relative.startswith("/") and
                all(part not in ("", ".", "..") for part in relative.split("/")) and
                relative != "files.sha256" and relative not in rows, "unsafe or duplicate inventory path")
        rows[relative] = checksum
    require(0 < len(rows) < 10000, "invalid inventory size")
    present = set()
    for path in bundle.rglob("*"):
        require(not path.is_symlink() and (path.is_dir() or path.is_file()), "linked or special Bundle entry")
        stat = path.stat()
        require(stat.st_uid == 0 and not stat.st_mode & 0o022, "Bundle entries require protected root ownership")
        if path.is_file() and path.relative_to(bundle).as_posix() != "files.sha256":
            present.add(path.relative_to(bundle).as_posix())
    require(present == set(rows), "Bundle contains missing or unlisted files")
    for relative, checksum in rows.items():
        require(digest(bundle / relative) == checksum, "Bundle checksum mismatch")
    info = json.loads((bundle / "bundle-info").read_text())
    require(info == expected, "Bundle component/software/system identity mismatch")
    manifest = (bundle / "manifest.yaml").read_text()
    require(re.search(r"(?m)^  id: nginx\s*$", manifest) and
            re.search(r"(?m)^  version: " + re.escape(expected["packageVersion"]) + r"\s*$", manifest),
            "Bundle manifest identity mismatch")
    lock = json.loads((bundle / "repository-lock.json").read_text())
    require(lock.get("schemaVersion") == 1 and lock.get("publisherFingerprint") == KEY_FINGERPRINT,
            "invalid native repository lock")
    package_root = bundle / "packages" / expected["osId"] / expected["osVersion"] / expected["architecture"]
    require(package_root.is_dir(), "native package closure missing")
    packages = {p.name: digest(p) for p in package_root.iterdir() if p.is_file()}
    require(packages and all(p.endswith(".rpm") for p in packages), "mixed or missing native RPM closure")
    locked = lock.get("packages", [])
    require(len(locked) == len(packages) and {p["file"]: p["sha256"] for p in locked} == packages,
            "native repository lock differs from payload inventory")
    require(digest(bundle / "scripts/keys/RPM-GPG-KEY-Rocky-9") == KEY_SHA256,
            "native publisher key checksum mismatch")
    return package_root, lock


def signed_packages(root, work):
    files = sorted(root.iterdir())
    require(files and all(p.is_file() and not p.is_symlink() and p.suffix == ".rpm" and
                          SAFE_PATH.fullmatch(p.name) for p in files), "only flat native RPM input is allowed")
    database = work / "rpmdb"
    database.mkdir(mode=0o700)
    if Path("/sys/fs/selinux/enforce").exists():
        command("chcon", "--reference=/var/lib/rpm", str(work), str(database))
    command("rpm", "--dbpath", str(database), "--initdb")
    key = Path(__file__).parent / "keys/RPM-GPG-KEY-Rocky-9"
    require(key.is_file() and not key.is_symlink() and digest(key) == KEY_SHA256, "pinned signing key mismatch")
    command("rpm", "--dbpath", str(database), "--import", str(key))
    staged, records, identities = [], [], set()
    for index, source in enumerate(files):
        target = work / (str(index) + ".rpm")
        shutil.copyfile(source, target)
        signature = command("rpm", "--dbpath", str(database), "--checksig", "--verbose", str(target))
        require(re.search(r"Signature.*: OK", signature) and not re.search(r"NOKEY|NOT OK|BAD|NOTTRUSTED", signature),
                "native RPM signature absent or untrusted")
        name, epoch, version, release, arch = command("rpm", "-qp", "--qf", "%{NAME}|%{EPOCHNUM}|%{VERSION}|%{RELEASE}|%{ARCH}", str(target)).strip().split("|")
        require(arch in ("x86_64", "noarch") and (name, arch) not in identities,
                "foreign architecture or multiple package versions in closure")
        require(not name.startswith("nginx"), "source Bundle must not install a distribution Nginx runtime")
        identities.add((name, arch))
        staged.append(str(target))
        records.append(dict(file=source.name, sha256=digest(target), name=name, epoch=epoch,
                            version=version, release=release, architecture=arch))
    return staged, dict(schemaVersion=1, publisherFingerprint=KEY_FINGERPRINT, packages=records)


def transaction(mode, paths, work):
    import dnf
    import rpm
    with dnf.Base() as base:
        base.conf.cachedir = str(work / "cache")
        base.conf.reposdir = []
        base.conf.plugins = False
        base.conf.install_weak_deps = False
        base.conf.obsoletes = False
        base.conf.best = True
        base.conf.substitutions["releasever"] = "9"
        base.fill_sack(load_available_repos=False)
        packages = base.add_remote_rpms(paths, strict=True)
        require(not list(base.repos.iter_enabled()), "remote repositories must remain absent")
        for choices in ROOTS:
            if any(list(base.sack.query().installed().filter(name=name, arch=["x86_64", "noarch"])) for name in choices):
                continue
            candidates = [p for name in choices for p in packages if p.name == name]
            require(candidates, "missing native dependency root: " + "/".join(choices))
            # Alternatives preserve an installed minimal/full provider. Only a
            # missing tool selects the preferred signed local provider.
            base.package_install(candidates[0], strict=True)
        base.resolve(allow_erasing=False)
        new, removed = list(base.transaction.install_set), list(base.transaction.remove_set)
        for old in removed:
            replacements = [p for p in new if (p.name, p.arch) == (old.name, old.arch)]
            require(len(replacements) == 1 and rpm.labelCompare(
                (str(replacements[0].epoch or 0), replacements[0].version, replacements[0].release),
                (str(old.epoch or 0), old.version, old.release)) >= 0,
                "refusing native package removal/replacement/downgrade")
        for package in new:
            require(package.localPkg() in paths, "transaction escaped the verified local closure")
        print(json.dumps(dict(mode=mode, install=sorted(map(str, new)), replace=sorted(map(str, removed)),
                              remoteRepositories=[], signedLocalPackages=len(packages)), sort_keys=True), flush=True)
        if mode == "install" and new:
            base.do_transaction()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("mode", choices=("validate", "lock", "plan", "install"))
    parser.add_argument("path", type=Path)
    parser.add_argument("--software", default="")
    parser.add_argument("--package-version", default="")
    parser.add_argument("--output", type=Path)
    args = parser.parse_args()
    native_profile()
    expected = dict(schemaVersion=1, component="nginx", packageVersion=args.package_version,
                    softwareVersion=args.software, osId="rocky", osVersion="9.9", architecture="amd64", packageManager="dnf")
    lock = None
    root = args.path
    if args.mode != "lock":
        root, lock = inventory(args.path, expected)
        if args.mode == "validate":
            return
    with tempfile.TemporaryDirectory(prefix="oneinstack-nginx-offline-") as temporary:
        work = Path(temporary)
        paths, actual = signed_packages(root, work)
        if args.mode == "lock":
            require(args.output is not None and not args.output.exists(), "new repository-lock output is required")
            args.output.write_text(json.dumps(actual, sort_keys=True, indent=2) + "\n")
        else:
            require(actual == lock, "native package headers/signatures differ from repository lock")
            transaction(args.mode, paths, work)


if __name__ == "__main__":
    try:
        main()
    except Exception as error:
        detail = getattr(error, "output", "")
        raise SystemExit("NGINX_OFFLINE_INPUT_REFUSED: " + str(error) + ("\n" + detail if detail else "")) from error
