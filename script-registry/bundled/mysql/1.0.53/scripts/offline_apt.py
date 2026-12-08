#!/usr/bin/python3
"""Validate an exact native Ubuntu Bundle and apply only a checked local APT transaction."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import platform
import pwd
import re
import shutil
import subprocess
import tempfile
from urllib.parse import unquote, urlparse

ROOTS = ("acl", "attr", "ca-certificates", "curl", "util-linux", "gnupg", "iproute2",
         "libaio1t64", "libncurses6", "libnuma1", "libtinfo6", "xz-utils", "python3-apt")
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
    require(platform.system() == "Linux" and platform.machine() == "aarch64" and
            (release.get("ID"), release.get("VERSION_ID")) == ("ubuntu", "24.04"),
            "MYSQL_OFFLINE_PROFILE_UNQUALIFIED: native Ubuntu APT profile does not match")
    require(os.geteuid() == 0, "native offline verification requires root")


def package_records(root):
    rows, seen = [], set()
    files = sorted(root.iterdir())
    require(files, "native DEB closure is empty")
    for source in files:
        require(source.is_file() and not source.is_symlink() and source.suffix == ".deb" and
                SAFE_PATH.fullmatch(source.name), "only flat native DEB input is allowed")
        name, version, arch = command("dpkg-deb", "--show", "--showformat=${Package}|${Version}|${Architecture}",
                                      str(source)).strip().split("|")
        require(re.fullmatch(r"[a-z0-9][a-z0-9+.-]+", name) and arch in ("arm64", "all") and
                re.fullmatch(r"[0-9][A-Za-z0-9.:+~_-]*", version) and (name, arch) not in seen,
                "foreign architecture, invalid header or duplicate package version")
        require(not name.startswith(("mysql", "mariadb", "percona")), "vendor Bundle must not install a distribution database runtime")
        seen.add((name, arch))
        rows.append(dict(file=source.name, sha256=digest(source), name=name, version=version, architecture=arch))
    return rows


def lock_packages(root):
    # Builder authentication: every exact DEB must match a binary hash from the
    # native APT cache whose Ubuntu index has passed native repository trust.
    import apt
    cache = apt.Cache()
    rows = package_records(root)
    for row in rows:
        require(row["name"] in cache, "native Ubuntu index lacks package")
        origins = []
        for version in cache[row["name"]].versions:
            if (version.version, version.architecture, version.record.get("SHA256")) != (
                    row["version"], row["architecture"], row["sha256"]):
                continue
            origins.extend(dict(origin=o.origin, archive=o.archive, component=o.component,
                                site=o.site, trusted=True) for o in version.origins
                           if o.trusted and o.origin == "Ubuntu" and
                           o.archive in ("noble", "noble-updates", "noble-security"))
        require(origins, "DEB hash/version has no trusted native Ubuntu signed-index provenance")
        row["origins"] = sorted(origins, key=lambda item: json.dumps(item, sort_keys=True))
    return dict(schemaVersion=1, publisher="Ubuntu", verification="native-signed-apt-index", packages=rows)


def inventory(bundle, expected):
    require(bundle.is_dir() and not bundle.is_symlink() and bundle.stat().st_uid == 0 and
            not bundle.stat().st_mode & 0o022, "Bundle requires protected root ownership")
    rows = {}
    for line in (bundle / "files.sha256").read_text().splitlines():
        match = re.fullmatch(r"([0-9a-f]{64})  ([^\n]+)", line)
        require(match is not None, "invalid checksum inventory record")
        checksum, relative = match.groups()
        require(SAFE_PATH.fullmatch(relative) and not relative.startswith("/") and
                all(p not in ("", ".", "..") for p in relative.split("/")) and
                relative != "files.sha256" and relative not in rows, "unsafe or duplicate inventory path")
        rows[relative] = checksum
    require(0 < len(rows) < 10000, "invalid inventory size")
    present = set()
    for path in bundle.rglob("*"):
        require(not path.is_symlink() and (path.is_file() or path.is_dir()), "linked or special Bundle entry")
        stat = path.stat()
        require(stat.st_uid == 0 and not stat.st_mode & 0o022, "unprotected Bundle entry")
        if path.is_file() and path.relative_to(bundle).as_posix() != "files.sha256":
            present.add(path.relative_to(bundle).as_posix())
    require(present == set(rows), "Bundle contains missing or unlisted files")
    for relative, checksum in rows.items():
        require(digest(bundle / relative) == checksum, "Bundle checksum mismatch")
    require(json.loads((bundle / "bundle-info").read_text()) == expected, "Bundle identity mismatch")
    manifest = (bundle / "manifest.yaml").read_text().splitlines()
    starts = [i for i, line in enumerate(manifest) if re.fullmatch(r"component:[ \t]*", line)]
    require(len(starts) == 1, "Bundle manifest component must be unambiguous")
    block = []
    for line in manifest[starts[0] + 1:]:
        if not line.strip() or line.lstrip().startswith("#"):
            continue
        if not line.startswith(" "):
            break
        block.append(line)
    require(block, "Bundle manifest component is empty")
    indent = min(len(line) - len(line.lstrip(" ")) for line in block)
    identity = {}
    for line in block:
        if len(line) - len(line.lstrip(" ")) != indent:
            continue
        key, separator, value = line.strip().partition(":")
        if separator and key in ("id", "version"):
            require(key not in identity, "Bundle manifest identity is duplicated")
            identity[key] = value.strip()
    require(identity == {"id": "mysql", "version": expected["packageVersion"]},
            "Bundle manifest identity mismatch")
    lock = json.loads((bundle / "repository-lock.json").read_text())
    require(lock.get("schemaVersion") == 1 and lock.get("publisher") == "Ubuntu" and
            lock.get("verification") == "native-signed-apt-index", "native APT repository lock missing")
    root = bundle / "packages/ubuntu/24.04/arm64"
    actual = package_records(root)
    locked = lock.get("packages", [])
    require(len(locked) == len(actual), "DEB closure differs from repository lock")
    for row, wanted in zip(actual, locked):
        require(row == {k: wanted.get(k) for k in row}, "DEB header/hash differs from authenticated lock")
        require(wanted.get("origins") and all(o.get("trusted") is True and o.get("origin") == "Ubuntu" and
                o.get("archive") in ("noble", "noble-updates", "noble-security") for o in wanted["origins"]),
                "native publisher provenance missing")
    return root, actual


def transaction(mode, root, records, work):
    # A root-owned temporary local repository is authenticated by the complete
    # Bundle inventory and its builder's signed-index lock, not by a remote
    # repository or an arbitrary system trusted=yes source.
    work.chmod(0o755)
    repo = work / "repo"
    repo.mkdir(mode=0o755)
    repo.chmod(0o755)
    index = []
    for number, row in enumerate(records):
        target = repo / (str(number) + ".deb")
        shutil.copyfile(root / row["file"], target)
        target.chmod(0o644)
        require(digest(target) == row["sha256"], "staged native DEB checksum mismatch")
        control = command("dpkg-deb", "--field", str(target)).rstrip()
        require(not re.search(r"(?m)^(Filename|Size|SHA256):", control), "unexpected repository fields in DEB control")
        index.append(control + "\nFilename: " + target.name + "\nSize: " + str(target.stat().st_size) +
                     "\nSHA256: " + row["sha256"] + "\n\n")
    (repo / "Packages").write_text("".join(index))
    (repo / "Packages").chmod(0o644)
    sources = work / "sources.list"
    sources.write_text("deb [trusted=yes] file:" + str(repo) + " ./\n")
    sources.chmod(0o644)
    for path in (work / "lists", work / "lists/partial", work / "archives", work / "archives/partial",
                 work / "empty-config", work / "empty-sources"):
        path.mkdir(mode=0o755)
        path.chmod(0o755)
    # Only public DEB transfer partials belong to APT's unprivileged downloader.
    # Explicit modes avoid inheriting the component's stricter process umask.
    downloader = pwd.getpwnam("_apt")
    for path in (work / "lists/partial", work / "archives/partial"):
        os.chown(path, downloader.pw_uid, downloader.pw_gid)
        path.chmod(0o700)
    (work / "empty.conf").write_text("")
    (work / "empty.conf").chmod(0o644)
    config = work / "apt.conf"
    config.write_text('Dir::Etc::Parts "' + str(work / "empty-config") + '";\nDir::Etc::main "' + str(work / "empty.conf") + '";\n' +
        'Dir::Etc::sourcelist "' + str(sources) + '";\nDir::Etc::sourceparts "' + str(work / "empty-sources") + '";\n' +
        'Dir::State::status "/var/lib/dpkg/status";\nDir::State::lists "' + str(work / "lists") + '";\n' +
        'Dir::Cache::archives "' + str(work / "archives") + '";\n' +
        'Dir::Cache::pkgcache "";\nDir::Cache::srcpkgcache "";\nAcquire::Languages "none";\n' +
        'APT::Install-Recommends "false";\nAPT::Install-Suggests "false";\n' +
        'APT::Get::AllowUnauthenticated "false";\nDPkg::Options { "--force-confdef"; "--force-confold"; };\n')
    config.chmod(0o644)
    require(not command("dpkg", "--audit").strip(), "MYSQL_OFFLINE_DPKG_PENDING: resolve the existing package transaction first")
    os.environ["APT_CONFIG"] = str(config)
    os.environ["DEBIAN_FRONTEND"] = "noninteractive"
    import apt
    import apt_pkg
    require(apt_pkg.config.find("Dir::Etc::parts") == str(work / "empty-config") and
            apt_pkg.config.find("Dir::Etc::sourceparts") == str(work / "empty-sources") and
            apt_pkg.config.find("Dir::State::status") == "/var/lib/dpkg/status", "isolated APT configuration was not loaded")
    for hook in ("DPkg::Pre-Invoke", "DPkg::Pre-Install-Pkgs", "DPkg::Post-Invoke",
                 "APT::Update::Post-Invoke", "APT::Update::Post-Invoke-Success"):
        require(not apt_pkg.config.value_list(hook), "system APT hooks must not be loaded")
    sources = apt_pkg.SourceList()
    sources.read_main_list()
    require(sources.list and all(urlparse(item.uri).scheme == "file" and
            not urlparse(item.uri).netloc and Path(unquote(urlparse(item.uri).path)) == repo
            for item in sources.list), "non-local APT repository configured")
    with apt_pkg.SystemLock():
        cache = apt.Cache()
        cache.update()
        cache.open(None)
        with cache.actiongroup():
            for name in ROOTS:
                require(name in cache, "native dependency root missing: " + name)
                package = cache[name]
                # An unavailable package with dpkg config-files residue can
                # have current_ver despite no installed payload. Consult the
                # native dpkg state and require a real authenticated candidate.
                if package._pkg.current_state != apt_pkg.CURSTATE_INSTALLED:
                    require(package._pkg.selected_state != apt_pkg.SELSTATE_HOLD,
                            "MYSQL_OFFLINE_PACKAGE_HELD: preserve the administrator package selection")
                    candidate = package.candidate
                    require(candidate is not None and any(
                        (row["name"], row["version"], row["architecture"], row["sha256"]) ==
                        (name, candidate.version, candidate.architecture, candidate.record.get("SHA256"))
                        for row in records), "MYSQL_OFFLINE_DEPENDENCY_MISSING: include the matching native DEB for " + name)
                    package.mark_install()
        require(cache.broken_count == 0, "native local dependency transaction is unsatisfied")
        changes = cache.get_changes()
        for package in changes:
            require(not package.marked_delete and not package.marked_downgrade, "refusing package removal/downgrade")
            require(package._pkg.current_state != apt_pkg.CURSTATE_INSTALLED,
                    "MYSQL_OFFLINE_SYSTEM_UPDATE_REQUIRED: refusing to upgrade an existing system package")
            require(package._pkg.selected_state != apt_pkg.SELSTATE_HOLD, "refusing to change a held package")
            version = package.candidate
            require(version is not None and any((r["name"], r["version"], r["architecture"], r["sha256"]) ==
                    (package.name, version.version, version.architecture, version.record.get("SHA256"))
                    for r in records), "transaction escaped the verified native DEB closure")
            uri = urlparse(version.uri)
            require(uri.scheme == "file" and not uri.netloc and Path(unquote(uri.path)).parent == repo,
                    "transaction attempted a non-local source")
        print(json.dumps(dict(mode=mode, install=sorted(p.name + "=" + p.candidate.version for p in changes),
                              remove=[], downgrade=[], remoteRepositories=[], nativeLocalDEBs=len(records))), flush=True)
        if mode == "install" and changes:
            require(cache.commit(allow_unauthenticated=False), "native APT transaction did not complete")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("mode", choices=("validate", "lock", "plan", "install"))
    parser.add_argument("path", type=Path)
    parser.add_argument("--software", default="")
    parser.add_argument("--package-version", default="")
    parser.add_argument("--output", type=Path)
    args = parser.parse_args()
    native_profile()
    expected = dict(schemaVersion=1, component="mysql", packageVersion=args.package_version,
                    softwareVersion=args.software, osId="ubuntu", osVersion="24.04", architecture="arm64", packageManager="apt")
    if args.mode == "lock":
        require(args.output is not None and not args.output.exists(), "new repository-lock output is required")
        args.output.write_text(json.dumps(lock_packages(args.path), indent=2, sort_keys=True) + "\n")
        return
    root, records = inventory(args.path, expected)
    if args.mode == "validate":
        return
    with tempfile.TemporaryDirectory(prefix="oneinstack-mysql-apt-") as temporary:
        transaction(args.mode, root, records, Path(temporary))


if __name__ == "__main__":
    try:
        main()
    except (ImportError, ModuleNotFoundError):
        raise SystemExit("MYSQL_OFFLINE_BOOTSTRAP_MISSING: install native python3-apt before importing this Bundle")
    except RuntimeError as error:
        raise SystemExit("MYSQL_OFFLINE_VALIDATION_FAILED: " + str(error))
    except Exception:
        raise SystemExit("MYSQL_OFFLINE_NATIVE_FAILED: native package verification or transaction failed; preserve the existing state")

