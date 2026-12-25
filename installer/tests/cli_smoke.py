#!/usr/bin/env python3
"""CLI contract: JSON, strict input, no writes during planning, idempotence, upgrade."""
import json
import os
from pathlib import Path
import subprocess
import tempfile

repo = Path(__file__).resolve().parents[2]
binary = repo / "installer/dotfiles-install"

def run(*args, ok=True, env=None):
    result = subprocess.run([str(binary), *map(str, args), "--json"], cwd=repo, text=True, capture_output=True, env=env)
    data = json.loads(result.stdout)
    assert (result.returncode == 0) == ok, (result.returncode, data, result.stderr)
    if not ok:
        assert data.get("error"), data
    return data

# --version plain and JSON output
ver_plain = subprocess.run([str(binary), "--version"], cwd=repo, text=True, capture_output=True, check=True)
assert ver_plain.stdout.strip(), ver_plain.stdout
ver_json = json.loads(subprocess.run([str(binary), "--version", "--json"], cwd=repo, text=True, capture_output=True, check=True).stdout)
assert ver_json.get("version") == ver_plain.stdout.strip(), (ver_json, ver_plain.stdout)

with tempfile.TemporaryDirectory(prefix="dotfiles-cli-") as temp:
    target = Path(temp) / "home"
    args = ("--profile", "installer/examples/config-only.json", "--target", target)
    assert run(*args, "--dry-run")["changed"]
    assert not target.exists(), "dry-run created target"
    assert run(*args, "--yes")["changed"]
    assert not run(*args, "--yes")["changed"]
    assert not run(*args, "--dry-run")["changed"]
    assert (target / ".config/fish/config.fish").is_file()
    run("--yes", ok=False)
    run("--tools", "does-not-exist", "--yes", ok=False)
    run("--tools", "git", "--packages=--evil", "--dry-run", ok=False)
    run("--tools", "git", "--no-configs", "--configs-only", "--yes", ok=False)
    run("--tools", "git", "--install", "--configs-only", "--yes", ok=False)
    run("--profile", "installer/examples/config-only.json", ok=False)
    profile = Path(temp) / "typo.yaml"
    profile.write_text("version: 1\nconfigz: false\n")
    run("--profile", profile, "--yes", ok=False)
    # CLI selection overrides replace profile.tools instead of adding to it.
    other = Path(temp) / "other"
    run("--profile", "installer/examples/config-only.json", "--tools", "git", "--target", other, "--yes")
    assert (other / ".config/git/config").exists()
    assert not (other / ".config/fish").exists()

    # --upgrade CLI & profile contract (no network required for skip / dry-run).
    clean_env = dict(os.environ, PATH="/usr/bin:/bin")
    bin_dir = Path(temp) / "bin"
    bin_dir.mkdir()
    uv_bin = bin_dir / "uv"
    uvx_bin = bin_dir / "uvx"
    uv_bin.write_bytes(b"#!/bin/sh\necho old-uv\n")
    uvx_bin.write_bytes(b"#!/bin/sh\necho old-uvx\n")
    uv_bin.chmod(0o755)
    uvx_bin.chmod(0o755)
    uv_mtime = uv_bin.stat().st_mtime_ns

    # Without --upgrade, existing release binaries are skipped even under --yes.
    res = run("--tools", "uv", "--no-configs", "--bin-dir", bin_dir, "--yes", env=clean_env)
    assert not res["changed"], res
    assert any(a["kind"] == "binary" and a["name"] == "uv" and a["status"] == "ok" for a in res["actions"]), res
    assert uv_bin.stat().st_mtime_ns == uv_mtime

    # With --dry-run --upgrade, reports planned upgrade and never modifies files.
    res = run("--tools", "uv", "--no-configs", "--bin-dir", bin_dir, "--upgrade", "--dry-run", env=clean_env)
    assert res["changed"], res
    assert any(a["kind"] == "binary" and a["name"] == "uv" and a["status"] == "planned (upgrade)" for a in res["actions"]), res
    assert uv_bin.read_bytes() == b"#!/bin/sh\necho old-uv\n"
    assert uv_bin.stat().st_mtime_ns == uv_mtime

    # Profile with upgrade: true works with --dry-run and can be overridden with --upgrade=false.
    up_profile = Path(temp) / "upgrade.yaml"
    up_profile.write_text("version: 1\ntools: [uv]\ninstall: true\nupgrade: true\nconfigs: false\n")
    res = run("--profile", up_profile, "--bin-dir", bin_dir, "--dry-run", env=clean_env)
    assert res["changed"], res
    assert any(a["kind"] == "binary" and a["name"] == "uv" and a["status"] == "planned (upgrade)" for a in res["actions"]), res
    res = run("--profile", up_profile, "--bin-dir", bin_dir, "--upgrade=false", "--dry-run", env=clean_env)
    assert not res["changed"], res
    assert any(a["kind"] == "binary" and a["name"] == "uv" and a["status"] == "ok" for a in res["actions"]), res

print("PASS CLI: strict profiles, version, JSON failures, overrides, dry-run, upgrade and idempotence")
