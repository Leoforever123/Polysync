#!/usr/bin/env python3
"""Real dpkg/pacman lifecycle tests in disposable roots, never the host database.

Run as a regular Linux user with unshare -Ur support. Supply two independently
built package directories and the application versions to install and upgrade.
"""
import argparse
from contextlib import ExitStack, contextmanager
from functools import partial
import hashlib
from http.server import SimpleHTTPRequestHandler, ThreadingHTTPServer
import io
import json
import os
from pathlib import Path
import shutil
import signal
import socket
import subprocess
import tarfile
import tempfile
from threading import Thread
import time
import urllib.error
import urllib.request


def run(*args, **kwargs):
    return subprocess.run([str(a) for a in args], check=True, **kwargs)


def port():
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 0))
        return listener.getsockname()[1]


def stop(process):
    if process.poll() is None:
        process.send_signal(signal.SIGTERM)
        try:
            process.wait(timeout=15)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait()
            raise AssertionError("Application did not stop after SIGTERM")
    assert process.returncode == 0, f"Application exit: {process.returncode}"


def start(binary, data, cache, ui, tcp, log):
    env = os.environ.copy()
    env["XDG_CACHE_HOME"] = str(cache)
    process = subprocess.Popen([str(binary), "-data-dir", str(data), "-ui", f"127.0.0.1:{ui}",
                                "-listen", f"127.0.0.1:{tcp}", "-open=false", "-tray=false"],
                               env=env, stdout=log, stderr=log)
    local_http = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    last_error = None
    try:
        for _ in range(100):
            if process.poll() is not None:
                raise AssertionError(f"Application exited during startup: {process.returncode}")
            try:
                with local_http.open(f"http://127.0.0.1:{ui}/api/status", timeout=.5) as response:
                    assert response.status == 200
                    return process
            except (urllib.error.URLError, TimeoutError) as error:
                last_error = error
                time.sleep(.05)
        raise AssertionError(f"Installed app did not become ready: {last_error}; {Path(log.name).read_text()}")
    except BaseException:
        stop(process)
        raise


def check_released(ui, tcp):
    for number in (ui, tcp):
        with socket.socket() as listener:
            # Match Go's listener behavior: an HTTP connection in TIME_WAIT is
            # not a live listener and must not prevent a legitimate restart.
            listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            listener.bind(("127.0.0.1", number))


def verify_payload(root):
    expected = ["usr/bin/polysync", "usr/bin/polysync-open", "usr/lib/systemd/user/polysync.service",
                "usr/share/applications/polysync.desktop", "usr/share/icons/hicolor/scalable/apps/polysync.svg",
                "usr/share/doc/polysync/copyright", "usr/share/doc/polysync/README.md",
                "usr/share/doc/polysync/THIRD_PARTY_NOTICES.txt"]
    for name in expected:
        assert (root / name).is_file(), f"Package missing {name}"
    for name in expected[:2]:
        assert os.access(root / name, os.X_OK), f"Not executable: {name}"
    assert b"\r" not in (root / "usr/bin/polysync-open").read_bytes()
    assert not (root / "etc/systemd/system/polysync.service").exists(), "System service unexpectedly installed"
    assert not list(root.glob("**/default.target.wants/polysync.service")), "Package auto-enabled service"
    run("desktop-file-validate", root / "usr/share/applications/polysync.desktop")
    # WSL has no running user manager. Validate the real unit using its isolated
    # installation path; runtime stop/restart is tested against the installed app.
    unit = root / "verify/polysync.service"
    unit.parent.mkdir(exist_ok=True)
    unit.write_text((root / expected[2]).read_text().replace("/usr/bin/polysync", str(root / "usr/bin/polysync")))
    runtime = root / "verify/runtime"
    runtime.mkdir(mode=0o700, exist_ok=True)
    run("systemd-analyze", "--user", "verify", unit, env=dict(os.environ, XDG_RUNTIME_DIR=str(runtime)))


def verify_artifacts(directory, version):
    for line in (directory / f"SHA256SUMS-linux-{version}-1-all.txt").read_text().splitlines():
        expected, name = line.split()
        assert hashlib.sha256((directory / name).read_bytes()).hexdigest() == expected, f"Checksum: {name}"
    for arch, machine in [("amd64", 62), ("arm64", 183)]:
        package = directory / f"polysync_{version}-1_{arch}.deb"
        assert run("dpkg-deb", "-f", package, "Architecture", capture_output=True, text=True).stdout.strip() == arch
        data = run("dpkg-deb", "--fsys-tarfile", package, capture_output=True).stdout
        with tarfile.open(fileobj=io.BytesIO(data)) as contents:
            for member in contents.getmembers():
                assert member.name in (".", "./usr") or member.name.startswith("./usr/"), member.name
                assert member.uid == member.gid == 0, member.name
            binary = contents.extractfile("./usr/bin/polysync").read()
            assert int.from_bytes(binary[18:20], "little") == machine
            assert hashlib.sha256(binary).digest() == hashlib.sha256((directory / f"polysync-linux-{arch}").read_bytes()).digest(), "Packaged binary differs from the final build"
    arch_package = directory / f"polysync-{version}-1-x86_64.pkg.tar.zst"
    binary = run("bsdtar", "-xOf", arch_package, "usr/bin/polysync", capture_output=True).stdout
    assert hashlib.sha256(binary).digest() == hashlib.sha256((directory / "polysync-linux-amd64").read_bytes()).digest()
    with tempfile.TemporaryDirectory(prefix="polysync-arch-recipe-") as temporary:
        recipe = Path(temporary)
        with tarfile.open(directory / f"polysync-{version}-1-arch-build.tar.gz") as bundle:
            bundle.extractall(recipe, filter="data")
        run("makepkg", "--verifysource", cwd=recipe)
        source = recipe / f"polysync-{version}-linux-amd64.tar.gz"
        with source.open("ab") as stream:
            stream.write(b"tampered")
        rejected = subprocess.run(["makepkg", "--verifysource"], cwd=recipe, capture_output=True)
        assert rejected.returncode != 0, "Arch recipe accepted a corrupted payload"
    print("PASS artifacts: manifests, both DEB architectures/content/ownership, Arch binary, offline recipe integrity and tamper rejection")


def lifecycle(kind, old, old_version, new, new_version, root):
    root.mkdir()
    db = root / ("var/lib/dpkg" if kind == "deb" else "var/lib/pacman")
    db.mkdir(parents=True)
    if kind == "deb":
        (db / "status").touch()
        def install(package):
            run("unshare", "-Ur", "dpkg", f"--root={root}", f"--log={root}/dpkg.log", "-i", package)
        def remove():
            run("unshare", "-Ur", "dpkg", f"--root={root}", f"--log={root}/dpkg.log", "--purge", "polysync")
        def version():
            return run("dpkg-query", f"--admindir={db}", "-W", "-f=${Version}", "polysync", capture_output=True, text=True).stdout
    else:
        cache = root / "var/cache/pacman/pkg"
        cache.mkdir(parents=True)
        hooks = root / "empty-hooks"
        hooks.mkdir()
        conf = root / "pacman.conf"
        conf.write_text("[options]\nArchitecture = x86_64\nSigLevel = Required DatabaseOptional\nLocalFileSigLevel = Optional\n")
        base = ["unshare", "-Ur", "pacman", "--root", str(root), "--dbpath", str(db), "--config", str(conf),
                "--cachedir", str(cache), "--logfile", str(root / "pacman.log"), "--hookdir", str(hooks), "--noconfirm"]
        def install(package):
            run(*base, "-U", package)
        def remove():
            run(*base, "-R", "polysync")
        def version():
            return run(*base, "-Q", "polysync", capture_output=True, text=True).stdout.split()[1]
    install(old)
    verify_payload(root)
    assert version().strip() == f"{old_version}-1"
    binary = root / "usr/bin/polysync"
    assert run(binary, "-version", capture_output=True, text=True).stdout.strip() == f"PolySync {old_version}"
    old_hash = hashlib.sha256(binary.read_bytes()).hexdigest()
    data, cache = root / "personal/config/Polysync", root / "personal/cache"
    ui, tcp = port(), port()
    with (root / "app.log").open("wb") as log:
        process = start(binary, data, cache, ui, tcp, log)
        stop(process)
        check_released(ui, tcp)
        config = data / "config.json"
        before = json.loads(config.read_text())
        assert before["identityPrivateKey"] and before["deviceId"]
        user_folder = root / "personal/files"
        user_folder.mkdir()
        (user_folder / "keep.txt").write_text("must survive upgrade and uninstall")
        before["pairedDevices"] = [{"id": "fixture-peer", "name": "Packaging test", "publicKey": before["identityPublicKey"]}]
        before["shares"] = [{"id": "fixture-share", "name": "Local test", "path": str(user_folder), "peerDeviceId": "fixture-peer", "state": "active", "autoSync": False, "intervalSeconds": 30}]
        config.write_text(json.dumps(before))
        history = data / "history/fixture-share/old.txt"
        history.parent.mkdir(parents=True)
        history.write_text("historical data")
        # Let the OLD app persist its normal JSON defaults before comparing
        # upgrade results; omitted fixture fields are not a migration failure.
        process = start(binary, data, cache, ui, tcp, log)
        stop(process)
        check_released(ui, tcp)
        before = json.loads(config.read_text())
        install(new)
        verify_payload(root)
        assert version().strip() == f"{new_version}-1"
        assert hashlib.sha256(binary.read_bytes()).hexdigest() != old_hash
        assert run(binary, "-version", capture_output=True, text=True).stdout.strip() == f"PolySync {new_version}"
        process = start(binary, data, cache, ui, tcp, log)
        stop(process)
        check_released(ui, tcp)
        after = json.loads(config.read_text())
        for key in ["deviceId", "identityPrivateKey", "identityPublicKey", "pairedDevices", "shares"]:
            assert after[key] == before[key], f"Upgrade changed {key}"
        remove()
        assert not binary.exists()
        assert not (root / "usr/lib/systemd/user/polysync.service").exists()
        assert not (root / "usr/share/applications/polysync.desktop").exists()
        assert json.loads(config.read_text())["identityPrivateKey"] == before["identityPrivateKey"]
        assert history.read_text() == "historical data"
        assert (user_folder / "keep.txt").read_text() == "must survive upgrade and uninstall"
    print(f"PASS {kind}: install, run, upgrade, restart/port release, identity/pairing/share retention, uninstall preserves files")


def local_api(ui, endpoint, body=None):
    request = urllib.request.Request(
        f"http://127.0.0.1:{ui}/api/{endpoint}",
        data=None if body is None else json.dumps(body).encode(),
        headers={"Content-Type": "application/json"},
    )
    with urllib.request.urlopen(request, timeout=5) as response:
        return json.load(response)


def eventually(check):
    deadline = time.monotonic() + 15
    while time.monotonic() < deadline:
        value = check()
        if value:
            return value
        time.sleep(.1)
    raise AssertionError("Timed out waiting for the paired devices to synchronize")


@contextmanager
def serve_repository(directory):
    class Handler(SimpleHTTPRequestHandler):
        def log_message(self, *_args):
            pass

    with ThreadingHTTPServer(("127.0.0.1", 0), partial(Handler, directory=directory)) as server:
        thread = Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            yield f"http://127.0.0.1:{server.server_port}"
        finally:
            server.shutdown()
            thread.join()


def check_invalid_repository(source, base, conf, options, root):
    for asset, error in [("polysync.db.sig", "invalid or corrupted database"),
                         (next(Path(source).glob("*.pkg.tar.zst")).name, "invalid or corrupted package")]:
        damaged = root / "damaged-repository"
        shutil.copytree(source, damaged)
        with (damaged / asset).open("r+b") as stream:
            stream.seek(-1, os.SEEK_END)
            last = stream.read(1)
            stream.seek(-1, os.SEEK_END)
            stream.write(bytes([last[0] ^ 1]))
        with serve_repository(damaged) as address:
            conf.write_text(options + f"\n[polysync]\nServer = {address}\n")
            result = subprocess.run([str(arg) for arg in (*base, "-Syyu")], capture_output=True,
                                    text=True, env=dict(os.environ, LC_ALL="C"))
            assert result.returncode != 0 and error in result.stderr, result.stdout + result.stderr
        shutil.rmtree(damaged)
        print(f"PASS rejected tampered {asset}")


def verify_arch_repository(old, old_version, new_version, source, public_key, root):
    cache, db = root / "package-cache", root / "package-db"
    cache.mkdir()
    db.mkdir()
    conf, keyring = root / "pacman.conf", root / "pacman-keyring"
    hooks = root / "empty-hooks"
    hooks.mkdir()
    keyring.mkdir(mode=0o700)
    base = ["unshare", "-Ur", "pacman", "--root", root, "--dbpath", db, "--config", conf,
            "--cachedir", cache, "--hookdir", hooks, "--gpgdir", keyring, "--logfile", root / "pacman.log",
            "--noconfirm"]
    options = "[options]\nArchitecture = x86_64\nSigLevel = Required\nLocalFileSigLevel = Optional\n"
    conf.write_text(options)
    run(*base, "-U", old)
    binary = root / "usr/bin/polysync"
    original = hashlib.sha256(binary.read_bytes()).digest()
    assert run(binary, "-version", capture_output=True, text=True).stdout.strip() == f"PolySync {old_version}"
    ui, tcp, peer_ui, peer_tcp = (port() for _ in range(4))
    data, peer_data = root / "personal/config", root / "peer/config"
    folder, peer_folder = root / "personal/files", root / "peer/files"
    folder.mkdir(parents=True)
    peer_folder.mkdir(parents=True)
    (folder / "keep.txt").write_text("paired before upgrading")
    config = data / "config.json"

    with ExitStack() as stack:
        log, peer_log = (stack.enter_context((root / name).open("wb")) for name in ("app.log", "peer.log"))
        # A running copy of the old executable remains the other end of the TLS pair.
        peer = start(binary, peer_data, root / "peer/cache", peer_ui, peer_tcp, peer_log)
        stack.callback(stop, peer)
        app = start(binary, data, root / "personal/cache", ui, tcp, log)
        try:
            peer_id = local_api(peer_ui, "status")["device"]["id"]
            session = local_api(ui, "pair/start", {"address": f"127.0.0.1:{peer_tcp}"})["sessionId"]
            request = eventually(lambda: local_api(peer_ui, "status").get("pairingRequests"))[0]
            local_api(peer_ui, f"pair/requests/{request['id']}/approve", {})
            code = eventually(lambda: local_api(peer_ui, "status")["pairingRequests"][0].get("code"))
            local_api(ui, "pair/confirm", {"sessionId": session, "code": code})
            share = local_api(ui, "shares/invite", {"deviceId": peer_id, "name": "Arch upgrade",
                              "path": str(folder), "autoSync": False, "intervalSeconds": 30})["id"]
            invite = eventually(lambda: local_api(peer_ui, "status").get("shareInvitations"))[0]
            local_api(peer_ui, f"share-invitations/{invite['id']}/accept", {"path": str(peer_folder), "autoSync": False})
            synced = peer_folder / "keep.txt"
            eventually(lambda: synced.is_file() and synced.read_text() == "paired before upgrading")
        finally:
            stop(app)
        check_released(ui, tcp)
        before = json.loads(config.read_text())
        assert before["pairedDevices"][0]["id"] == peer_id
        assert before["shares"][0]["id"] == share

        key = run("gpg", "--homedir", keyring, "--with-colons", "--show-keys", public_key,
                  capture_output=True, text=True).stdout.splitlines()
        fingerprint = next(record.split(":")[9] for record in key if record.startswith("fpr:"))
        key_tool = ["unshare", "-Ur", "pacman-key", "--gpgdir", keyring]
        run(*key_tool, "--init")
        run(*key_tool, "--add", public_key)
        run(*key_tool, "--lsign-key", fingerprint)

        # Strict repository policy applies to both package and database signatures.
        if not source.startswith("https://"):
            check_invalid_repository(source, base, conf, options, root)
            for file in cache.glob("*pkg.tar.zst*"):
                file.unlink()
        address = source if source.startswith("https://") else stack.enter_context(serve_repository(source))
        conf.write_text(options + f"\n[polysync]\nSigLevel = Required\nServer = {address}\n")
        # Force-refresh after the deliberately damaged endpoint, which served the same timestamps.
        if not source.startswith("https://"):
            for file in (db / "sync").glob("polysync.db*"):
                file.unlink()
        run(*base, "-Syu")
        assert run(*base, "-Q", "polysync", capture_output=True, text=True).stdout.strip() == f"polysync {new_version}-1"
        assert hashlib.sha256(binary.read_bytes()).digest() != original
        assert run(binary, "-version", capture_output=True, text=True).stdout.strip() == f"PolySync {new_version}"
        app = start(binary, data, root / "personal/cache", ui, tcp, log)
        try:
            after = json.loads(config.read_text())
            for field in ("deviceId", "identityPrivateKey", "identityPublicKey", "pairedDevices"):
                assert after[field] == before[field], f"pacman -Syu changed {field}"
            for field in ("id", "name", "path", "peerDeviceId", "state", "autoSync", "intervalSeconds"):
                assert after["shares"][0][field] == before["shares"][0][field], f"pacman -Syu changed share {field}"
            assert (folder / "keep.txt").read_text() == "paired before upgrading"
            (peer_folder / "keep.txt").write_text("edited by the existing peer after upgrading")
            local_api(ui, f"shares/{share}/sync", {})
            eventually(lambda: (folder / "keep.txt").read_text() == "edited by the existing peer after upgrading")
            assert list((data / "history" / share).rglob("keep.txt")), "No history after an incoming replacement"
        finally:
            stop(app)
        check_released(ui, tcp)
    print(f"PASS signed Arch repository: pacman -Syu {old_version} → {new_version}, same TLS pair and folder settings, post-upgrade sync and history verified")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--old-dir", type=Path, required=True)
    parser.add_argument("--new-dir", type=Path)
    parser.add_argument("--old-version", default="0.4.0")
    parser.add_argument("--new-version", default="0.4.1")
    parser.add_argument("--arch-repo", help="signed repository directory or HTTPS URL")
    parser.add_argument("--arch-key", type=Path, help="trusted release public key")
    args = parser.parse_args()
    if args.arch_repo:
        if not args.arch_key:
            parser.error("--arch-repo requires --arch-key")
        old = args.old_dir.resolve() / f"polysync-{args.old_version}-1-x86_64.pkg.tar.zst"
        manifest = args.old_dir / f"SHA256SUMS-linux-{args.old_version}-1-all.txt"
        checksums = {name: digest for digest, name in map(str.split, manifest.read_text().splitlines())}
        assert hashlib.sha256(old.read_bytes()).hexdigest() == checksums[old.name]
        with tempfile.TemporaryDirectory(prefix="polysync-arch-repo-test-") as temporary:
            verify_arch_repository(old, args.old_version, args.new_version, args.arch_repo,
                                   args.arch_key.resolve(), Path(temporary))
        return
    if not args.new_dir:
        parser.error("--new-dir is required without --arch-repo")
    verify_artifacts(args.old_dir.resolve(), args.old_version)
    run("unshare", "-Ur", "true")
    with tempfile.TemporaryDirectory(prefix="polysync-package-test-") as temporary:
        for kind, suffix in [("deb", "_{version}-1_amd64.deb"), ("arch", "-{version}-1-x86_64.pkg.tar.zst")]:
            old = args.old_dir.resolve() / ("polysync" + suffix.format(version=args.old_version))
            new = args.new_dir.resolve() / ("polysync" + suffix.format(version=args.new_version))
            lifecycle(kind, old, args.old_version, new, args.new_version, Path(temporary) / kind)


if __name__ == "__main__":
    main()
