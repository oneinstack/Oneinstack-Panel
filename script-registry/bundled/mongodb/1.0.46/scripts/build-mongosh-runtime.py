#!/usr/bin/env python3
"""Build the private mongosh security assembly on a qualified Linux build host.

Usage: python3.9 build-mongosh-runtime.py OUTPUT_DIR ARCH INPUTS_DIR NPM_CACHE
Activate the host's qualified C++20 compiler before running this build tool.
INPUTS_DIR supplies signed Node sums/archive, the official CLI archive, and the
selected signed native prebuilds. npm ci/audits use the official registry; native
compilation runs in a network namespace using the verified local Node headers.
Target installs never execute this builder or use the registry.
"""

import base64
import gzip
import hashlib
import json
import os
import platform
import re
import signal
import shutil
import subprocess
import sys
import tarfile
import tempfile
from pathlib import Path, PurePosixPath


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def digest(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def verify_digest(path, expected):
    require(path.is_file() and digest(path) == expected, "SHA256 mismatch: " + path.name)


def run(args, *, cwd=None, env=None, data=None):
    process = subprocess.Popen(args, cwd=cwd, env=env, stdin=subprocess.PIPE,
                               stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                               start_new_session=True)
    try:
        stdout, stderr = process.communicate(data, timeout=600)
    except subprocess.TimeoutExpired:
        os.killpg(process.pid, signal.SIGKILL)
        stdout, stderr = process.communicate()
        sys.stderr.buffer.write(stdout + stderr)
        raise RuntimeError("build command timed out after 600 seconds: " + str(args[0]))
    if process.returncode:
        # Preserve build diagnostics in the caller's private log, not a task API.
        sys.stderr.buffer.write(stdout + stderr)
        raise RuntimeError("build command failed: " + str(args[0]))
    return stdout


def contained(parent, child):
    try:
        child.relative_to(parent)
        return True
    except ValueError:
        return False


def extract(archive, destination, strip_prefix=False):
    """Validate paths and links before extracting fixed authenticated inputs."""
    with tarfile.open(archive) as source:
        members = source.getmembers()
        roots = set()
        for member in members:
            path = PurePosixPath(member.name)
            require(not path.is_absolute() and ".." not in path.parts, "unsafe archive path")
            require(member.isfile() or member.isdir() or member.issym() or member.islnk(),
                    "unsupported archive entry")
            if path.parts:
                roots.add(path.parts[0])
            target = (destination / member.name).resolve()
            require(contained(destination, target), "archive path escapes destination")
            if member.issym():
                require(not PurePosixPath(member.linkname).is_absolute(), "absolute archive symlink")
                link_target = (target.parent / member.linkname).resolve()
                require(contained(destination, link_target), "archive symlink escapes destination")
            if member.islnk():
                require(not PurePosixPath(member.linkname).is_absolute(), "absolute archive hardlink")
                require(contained(destination, (destination / member.linkname).resolve()),
                        "archive hardlink escapes destination")
        require(not strip_prefix or len(roots) == 1, "archive must have one top-level directory")
        # Only authenticated archives whose entire member list was checked reach here.
        if hasattr(tarfile, "data_filter"):
            source.extractall(destination, filter="data")
        else:
            source.extractall(destination)
    return destination / next(iter(roots)) if strip_prefix else destination


def verify_gpg(archive, signature, key, fingerprint, work, clearsigned=False):
    # Keep Unix socket paths short and avoid starting an agent for public keys.
    home = Path(tempfile.mkdtemp(prefix="gpg-", dir=work))
    prefix = ["gpg", "--no-options", "--batch", "--homedir", str(home),
              "--no-autostart", "--no-auto-key-retrieve", "--no-auto-key-import"]
    keyring = home / "publisher.gpg"
    run(prefix + ["--dearmor", "--output", str(keyring), str(key)])
    args = prefix + ["--no-default-keyring", "--keyring", str(keyring), "--status-fd", "2"]
    args += ["--decrypt", str(signature)] if clearsigned else ["--verify", str(signature), str(archive)]
    result = subprocess.run(args, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    valid = [line.split() for line in result.stderr.decode().splitlines()
             if line.startswith("[GNUPG:] VALIDSIG ")]
    require(result.returncode == 0 and any(fingerprint in line[2:] for line in valid),
            "pinned publisher signature validation failed: " + archive.name)
    return result.stdout


def json_write(path, value):
    path.write_text(json.dumps(value, indent=2, sort_keys=True) + "\n")


def build(output, arch, inputs, cache):
    recipe_dir = Path(__file__).resolve().parent.parent / "runtime"
    recipe = json.loads((recipe_dir / "recipe.json").read_text())
    require(recipe["schemaVersion"] == 1, "unsupported runtime recipe")
    require(platform.system() == "Linux", "use a real qualified Linux build host")
    require({"aarch64": "arm64", "x86_64": "amd64"}.get(platform.machine()) == arch,
            "native build architecture does not match requested artifact")
    require(os.geteuid() == 0, "native build requires a private root network namespace")
    require(output.is_absolute() and not output.exists() and not output.is_symlink(),
            "choose a new absolute immutable output directory")
    archive_output = Path(str(output) + ".tar.gz")
    require(not archive_output.exists() and not archive_output.is_symlink(), "output archive exists")
    protected = [recipe_dir.parent.resolve(), inputs, cache, Path("/usr"), Path("/etc"), Path("/home")]
    require(output not in [Path("/"), Path("/tmp"), Path("/var/tmp"), Path("/opt"), Path("/root")],
            "unsafe output root")
    for path in protected:
        require(not contained(output, path) and not contained(path, output),
                "output overlaps a protected source/input/system path")
    for tool in ["gpg", "readelf", "ldd", "make", "c++", "unshare"]:
        require(shutil.which(tool), "missing build tool: " + tool)
    require(inputs.is_dir(), "missing authenticated input directory")
    cache.mkdir(parents=True, exist_ok=True)
    output.parent.mkdir(parents=True, exist_ok=True)
    work = Path(tempfile.mkdtemp(prefix=".mongosh-runtime-build.", dir=output.parent)).resolve()
    try:
        node_recipe = recipe["node"]
        node_archive = inputs / node_recipe["archives"][arch]["filename"]
        verify_digest(recipe_dir / "node-release-signer.asc", node_recipe["publicKeySHA256"])
        sums = verify_gpg(inputs / "SHASUMS256.txt", inputs / "SHASUMS256.txt.asc",
                          recipe_dir / "node-release-signer.asc", node_recipe["signerFingerprint"],
                          work, clearsigned=True).decode()
        signed_sums = dict((line.split()[1], line.split()[0])
                          for line in sums.splitlines() if line.strip())
        require(signed_sums.get(node_archive.name) == node_recipe["archives"][arch]["sha256"],
                "recipe and authenticated Node SHA disagree")
        verify_digest(node_archive, signed_sums[node_archive.name])
        node_parent = work / "node-input"
        node_parent.mkdir()
        node_sdk = extract(node_archive, node_parent, strip_prefix=True)
        node = node_sdk / "bin/node"
        env = os.environ.copy()
        env.update(PATH=str(node_sdk / "bin") + ":" + env.get("PATH", "/usr/bin:/bin"),
                   SOURCE_DATE_EPOCH=str(recipe["sourceDateEpoch"]),
                   npm_config_cache=str(cache), npm_config_registry="https://registry.npmjs.org",
                   npm_config_update_notifier="false", npm_config_nodedir=str(node_sdk),
                   npm_config_python=sys.executable)
        require(run([str(node), "--version"], env=env).decode().strip() == "v" + node_recipe["version"],
                "wrong private Node version")
        cli = recipe["cli"]
        cli_archive = inputs / cli["filename"]
        require("sha512-" + base64.b64encode(hashlib.sha512(cli_archive.read_bytes()).digest()).decode()
                == cli["integrity"], "official CLI registry integrity mismatch")
        # Verify the exact registry package/version/integrity statement, including
        # the vendored CLI that npm audit cannot see as a file: dependency.
        verifier = r"""
const crypto = require('crypto'), r = JSON.parse(process.argv[1]);
if (r.registrySignature.keyid !== r.registryPublicKey.keyid ||
    r.registryPublicKey.expires !== null ||
    !crypto.verify('sha256', Buffer.from(r.signatureMessage),
      {key: Buffer.from(r.registryPublicKey.key, 'base64'), format:'der', type:'spki'},
      Buffer.from(r.registrySignature.sig, 'base64'))) throw Error('CLI publisher signature failed');
"""
        run([str(node), "-e", verifier, json.dumps(cli)], env=env)
        print("phase: fixed official inputs authenticated", flush=True)
        cli_parent = work / "cli-input"
        cli_parent.mkdir()
        official_cli = extract(cli_archive, cli_parent, strip_prefix=True)
        app = work / "app"
        (app / "vendor").mkdir(parents=True)
        shutil.copytree(official_cli, app / "vendor/cli-repl")
        vendor = app / "vendor/cli-repl"
        (vendor / "npm-shrinkwrap.json").unlink()
        vendor_package = json.loads((vendor / "package.json").read_text())
        require(vendor_package["name"] == "@mongosh/cli-repl" and
                vendor_package["version"] == cli["version"], "wrong official CLI package")
        vendor_package.pop("devDependencies", None)
        (vendor / "package.json").write_text(json.dumps(vendor_package, indent=2) + "\n")
        for name, expected in [("package-lock.json", recipe["lockSHA256"]),
                               ("package.json", recipe["rootPackageSHA256"])]:
            verify_digest(recipe_dir / name, expected)
            shutil.copyfile(recipe_dir / name, app / name)
        npm = [str(node), str(node_sdk / "lib/node_modules/npm/bin/npm-cli.js")]
        run(npm + ["ci", "--ignore-scripts", "--omit=dev", "--no-audit", "--no-fund"], cwd=app, env=env)
        verify_digest(app / "package-lock.json", recipe["lockSHA256"])
        print("phase: exact production dependencies installed without lifecycle scripts", flush=True)
        signatures = run(npm + ["audit", "signatures", "--omit=dev"], cwd=app, env=env).decode()
        require(re.search(r"[1-9]\d* packages have verified registry signatures", signatures),
                "registry signature audit did not produce a verified count")
        audit = json.loads(run(npm + ["audit", "--omit=dev", "--json"], cwd=app, env=env))
        require(audit["metadata"]["vulnerabilities"]["total"] == 0, "production dependency audit failed")
        print("phase: registry signatures and current dependency audit passed", flush=True)
        patch = recipe["snippetManager"]
        consumer = app / patch["file"]
        verify_digest(consumer, patch["originalSHA256"])
        content = consumer.read_text()
        require(content.count(patch["oldCall"]) == 1, "unexpected tar consumer source")
        consumer.write_text(content.replace(patch["oldCall"], patch["newCall"]))
        verify_digest(consumer, patch["patchedSHA256"])
        native = recipe["nodeDriver"]
        verify_digest(recipe_dir / "node-driver.asc", native["publicKeySHA256"])
        upstream_arch = {"amd64": "x64", "arm64": "arm64"}[arch]
        for name in ["kerberos", "mongodb-client-encryption"]:
            version = recipe["nativeModules"][name]
            filename = name + "-v" + version + "-napi-v9-linux-" + upstream_arch + ".tar.gz"
            for asset in [filename, filename + ".sig"]:
                pin = next(item for item in native["assets"] if item["name"] == asset)
                verify_digest(inputs / asset, pin["sha256"])
            verify_gpg(inputs / filename, inputs / (filename + ".sig"),
                       recipe_dir / "node-driver.asc", native["publisherFingerprint"], work)
            extract(inputs / filename, app / "node_modules" / name)
        for name, version in recipe["nativeModules"].items():
            require(json.loads((app / "node_modules" / name / "package.json").read_text())["version"]
                    == version, "unexpected native module version")
        original_makefiles = {path.relative_to(app) for path in app.rglob("*.mk")}
        # npm lifecycle scripts cannot download alternative prebuilds or headers.
        env.update(npm_config_offline="true", npm_config_build_from_source="true",
                   CFLAGS=env.get("CFLAGS", "") + " -ffile-prefix-map=" + str(work) + "=.",
                   CXXFLAGS=env.get("CXXFLAGS", "") + " -ffile-prefix-map=" + str(work) + "=.")
        run(["unshare", "--net"] + npm + ["rebuild"] + recipe["rebuildModules"] +
            ["--offline", "--ignore-scripts=false", "--foreground-scripts"], cwd=app, env=env)
        print("phase: native modules rebuilt without network", flush=True)
        # node-gyp also emits absolute build-path make fragments beside shared
        # node-addon-api sources. They are not runtime inputs; retain any .mk
        # files that actually came from the authenticated registry packages.
        for path in app.rglob("*.mk"):
            if path.relative_to(app) not in original_makefiles:
                path.unlink()
        for name in recipe["rebuildModules"]:
            build_dir = app / "node_modules" / name / "build"
            binaries = list((build_dir / "Release").glob("*.node"))
            require(len(binaries) == 1, "unexpected native build output")
            binary_data = binaries[0].read_bytes()
            binary_name = binaries[0].name
            shutil.rmtree(build_dir)
            (build_dir / "Release").mkdir(parents=True)
            (build_dir / "Release" / binary_name).write_bytes(binary_data)
        rows = []
        for binary in sorted(app.rglob("*.node")):
            versions = run(["readelf", "-V", str(binary)]).decode()
            entry = {"path": str(binary.relative_to(app)), "sha256": digest(binary)}
            for label, pattern in [("glibc", r"\bGLIBC_(\d+(?:\.\d+)+)"),
                                   ("glibcxx", r"\bGLIBCXX_(\d+(?:\.\d+)+)")]:
                values = sorted(set(re.findall(pattern, versions)),
                                key=lambda value: tuple(map(int, value.split("."))))
                require(not values or tuple(map(int, values[-1].split("."))) <=
                        tuple(map(int, recipe["abiCeilings"][label].split("."))),
                        "native module exceeds declared oldest ABI: " + str(binary.relative_to(app)))
                entry[label] = values
            clean = {"HOME": str(work), "PATH": "/usr/bin:/bin"}
            require("not found" not in run(["ldd", str(binary)], env=clean).decode(),
                    "native system library unavailable")
            rows.append(entry)
        require(len(rows) == 6, "expected all six native capabilities")
        payload = work / "payload"
        private = payload / "libexec/mongosh"
        private.mkdir(parents=True)
        shutil.move(str(app), str(private / "app"))
        shutil.copyfile(node, private / "node")
        (private / "node").chmod(0o755)
        (payload / "bin").mkdir()
        wrapper = payload / "bin/mongosh"
        wrapper.write_text('#!/bin/sh\nset -eu\nruntime=$(CDPATH= cd -- "$(dirname -- "$0")/../libexec/mongosh" && pwd -P)\nPATH="$runtime:${PATH:-/usr/bin:/bin}"\nexport PATH\nexec "$runtime/node" "$runtime/app/node_modules/@mongosh/cli-repl/bin/mongosh.js" "$@"\n')
        wrapper.chmod(0o755)
        (payload / "licenses").mkdir()
        shutil.copyfile(node_sdk / "LICENSE", payload / "licenses/Node-LICENSE")
        (payload / "NOTICE.txt").write_text(recipe["ownershipNotice"] + "\n")
        clean = {"HOME": str(work), "PATH": "/usr/bin:/bin"}
        require(run([str(wrapper), "--version"], env=clean).decode().strip() == cli["version"],
                "private wrapper version check failed")
        module_probe = "for(const n of " + json.dumps(list(recipe["nativeModules"])) + "){require(n)};"
        run([str(private / "node"), "-e", module_probe], cwd=private / "app", env=clean)
        proof = "if(process.version!=='v" + node_recipe["version"] + "')throw Error('wrong Node'); print(6*7)"
        require(run([str(wrapper), "--nodb", "--norc", "--quiet", "--eval", proof],
                    env=clean).decode().strip() == "42", "private runtime evaluation failed")
        info = {"composition": recipe["composition"], "architecture": arch,
                "mongoshVersion": cli["version"], "nodeVersion": node_recipe["version"],
                "nodeBinarySHA256": digest(private / "node"), "nodeArchiveSHA256": digest(node_archive),
                "cliArchiveSHA256": digest(cli_archive), "recipeSHA256": digest(recipe_dir / "recipe.json"),
                "lockSHA256": recipe["lockSHA256"], "snippetPatchedSHA256": patch["patchedSHA256"],
                "nativeModules": rows, "productionDependencyVulnerabilities": 0,
                "registrySignatures": int(re.search(r"(\d+) packages have verified registry signatures",
                                                  signatures).group(1)),
                "registryAttestations": int(re.search(r"(\d+) packages have verified attestations",
                                                    signatures).group(1))}
        json_write(payload / "runtime-info.json", info)
        regular = sorted(path for path in payload.rglob("*") if path.is_file() and not path.is_symlink())
        (payload / "files.sha256").write_text("".join(digest(path) + "  " +
                                                   path.relative_to(payload).as_posix() + "\n"
                                                   for path in regular))
        # Fixed metadata and compression headers make repeated assemblies
        # comparable. A second build is still required before claiming equality.
        temp_archive = work / "runtime.tar.gz"
        with temp_archive.open("wb") as raw:
            with gzip.GzipFile(filename="", mode="wb", fileobj=raw, mtime=0) as compressed:
                with tarfile.open(fileobj=compressed, mode="w|", format=tarfile.GNU_FORMAT) as result:
                    for path in sorted(payload.rglob("*")):
                        relative = path.relative_to(payload).as_posix()
                        entry = result.gettarinfo(str(path), arcname=relative)
                        require(contained(payload, path.resolve()), "runtime link escapes payload")
                        entry.uid = entry.gid = 0
                        entry.uname = entry.gname = ""
                        entry.mtime = recipe["sourceDateEpoch"]
                        entry.mode = 0o755 if path.is_dir() or os.access(path, os.X_OK) else 0o644
                        if entry.isfile():
                            with path.open("rb") as source:
                                result.addfile(entry, source)
                        else:
                            result.addfile(entry)
        shutil.move(str(payload), str(output))
        shutil.move(str(temp_archive), str(archive_output))
        print(json.dumps({"output": str(output), "archive": str(archive_output),
                          "sha256": digest(archive_output), "composition": recipe["composition"]}))
    finally:
        shutil.rmtree(work)


if __name__ == "__main__":
    try:
        require(sys.version_info >= (3, 9), "Python 3.9+ required on the build host")
        require(len(sys.argv) == 5 and sys.argv[2] in ["amd64", "arm64"],
                "Usage: build-mongosh-runtime.py OUTPUT_DIR ARCH INPUTS_DIR NPM_CACHE")
        build(Path(sys.argv[1]).resolve(), sys.argv[2],
              Path(sys.argv[3]).resolve(), Path(sys.argv[4]).resolve())
    except Exception as error:
        print("MONGOSH_RUNTIME_BUILD_FAILED: " + str(error), file=sys.stderr)
        sys.exit(1)
