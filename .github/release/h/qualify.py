"""Qualify the MCP consumer, build pinned archives, and issue release evidence."""
import argparse
from contextlib import contextmanager
import hashlib
import json
import os
from pathlib import Path
import re
import runpy
import signal
import socket
import subprocess
import sys
import tempfile
import time
import urllib.request

from packaging import BINARY, TARGETS, VERSION, check_archive, check_native, digest, name, require

REPO = f"tree-db/{BINARY}"
ENGINE = "https://github.com/tree-db/treedb"
MODULE = "treedb.dev"
REF = f"{REPO}/.github/workflows/qualify-engine.yml@refs/heads/main"
SHA = r"[a-f0-9]{40}"
TESTS = {
    "index-reopen": (f"github.com/{REPO}/internal/daemon", "TestDaemonAutoReopenOnRecoveryRequiredSyncAndSingleRetry"),
    "json-policy": (f"github.com/{REPO}/internal/jsoncodec", "TestEnforceJSONPolicyAST"),
    "server-json": (f"github.com/{REPO}/cmd/{BINARY}", "TestServerJSON_MatchesOfficialMCPSchemaConstraints"),
}


def output_json(path, value):
    path.write_text(json.dumps(value, indent=2, sort_keys=True) + "\n")


def git(source, *args):
    return subprocess.check_output(["git", "-C", source, *args], text=True, timeout=45).strip()


def pairs(entries):
    result = {}
    for key, value in entries:
        require(key not in result, f"duplicate request field {key}")
        result[key] = value
    return result


def read_request(raw, source):
    request = json.loads(raw, object_pairs_hook=pairs)
    require(type(request.get("schema_version")) is int and request["schema_version"] == 1,
            "unsupported request version")
    engine_sha, candidate = request["engine_sha"], request["consumer_shas"]["mcp"]
    require(all(isinstance(x, str) and re.fullmatch(SHA, x) for x in (engine_sha, candidate)),
            "invalid engine or MCP source commit")
    require(os.environ.get("GITHUB_REPOSITORY") == REPO and os.environ.get("GITHUB_WORKFLOW_REF") == REF
            and os.environ.get("GITHUB_REF") == "refs/heads/main"
            and os.environ.get("GITHUB_EVENT_NAME") == "workflow_dispatch", "wrong workflow identity")
    require(candidate == os.environ.get("GITHUB_WORKFLOW_SHA") == os.environ.get("GITHUB_SHA")
            and candidate == git(source, "rev-parse", "HEAD"), "workflow and source commit differ from request")
    return request


def validate_contract(request, engine):
    require(git(engine, "rev-parse", "HEAD") == request["engine_sha"]
            and not git(engine, "status", "--porcelain"), "wrong or dirty engine checkout")
    policy = engine / ".github" / "release-policy.json"
    policy_digest = hashlib.sha256(policy.read_bytes()).hexdigest()
    require(policy_digest == request["policy_sha256"], "engine policy differs from requested bytes")
    namespace = runpy.run_path(str(policy.parent / "release" / "a" / "contract.py"))
    namespace["check_request"](request, policy_digest)


def prepare(source, path):
    request = read_request(os.environ["QUALIFICATION_REQUEST"], source)
    sha = request["engine_sha"]
    headers = {"Accept": "application/vnd.github+json"}
    token = os.environ.get("QUALIFICATION_READ_TOKEN")
    if token:
        headers["Authorization"] = "Bearer " + token
    api = f"https://api.github.com/repos/tree-db/treedb/compare/{sha}...main?per_page=1"
    with urllib.request.urlopen(urllib.request.Request(api, headers=headers), timeout=20) as response:
        compare = json.load(response)
    require(compare["status"] in ("ahead", "identical") and compare["merge_base_commit"]["sha"] == sha,
            "engine commit is outside upstream main")
    version = request["module_versions"]["mcp"]
    name(version, "linux-amd64")
    output_json(path, request)
    with Path(os.environ["GITHUB_OUTPUT"]).open("a") as output:
        output.write(f"engine_sha={sha}\nversion={version}\n")


def environment():
    env = os.environ.copy()
    for key in ("GITHUB_TOKEN", "GH_TOKEN", "QUALIFICATION_READ_TOKEN", "ACTIONS_RUNTIME_TOKEN"):
        env.pop(key, None)
    env.update(GOWORK="off", GOTOOLCHAIN="local", GOENV="off", GOPROXY="https://proxy.golang.org",
               GOSUMDB="sum.golang.org", GOPRIVATE="", GONOSUMDB="", GONOPROXY="")
    return env


def command(args, source, env, timeout, log=None):
    print("+", " ".join(map(str, args)), flush=True)
    if log is None:
        return subprocess.check_output(args, cwd=source, env=env, timeout=timeout, text=True)
    with log.open("w") as stream:
        stream.write("+ " + " ".join(map(str, args)) + "\n")
        stream.flush()
        with subprocess.Popen(args, cwd=source, env=env, stdout=stream, stderr=subprocess.STDOUT,
                              start_new_session=True) as task:
            try:
                status = task.wait(timeout=timeout)
            finally:
                try:
                    os.killpg(task.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
    require(status == 0, f"{Path(log).name} failed (exit {status})")


def module_origin(record, request):
    version = request["module_versions"]["engine"]
    origin = record.get("Origin", {})
    require(record.get("Path") == MODULE and record.get("Version") == version
            and record.get("Sum", "").startswith("h1:") and origin.get("VCS") == "git"
            and origin.get("URL") == ENGINE and origin.get("Ref") == f"refs/tags/{version}"
            and origin.get("Hash") == request["engine_sha"], "public module differs from engine release pin")


@contextmanager
def module_checkout(source, engine, request, mode):
    validate_contract(request, engine)
    # Keep the Unix sockets created by go test within sockaddr_un's path limit.
    with tempfile.TemporaryDirectory(prefix="hm-", dir="/tmp") as temp:
        work = Path(temp) / "mcp"
        scratch = Path(temp) / "tmp"
        scratch.mkdir()
        # Go embeds the source revision only when the checkout has a .git directory.
        git(source, "clone", "--quiet", "--local", "--no-checkout", "--no-tags", str(source), str(work))
        git(work, "checkout", "--quiet", "--detach", request["consumer_shas"]["mcp"])
        env = environment()
        env["TMPDIR"] = str(scratch)
        original = json.loads(command(["go", "mod", "edit", "-json"], work, env, 60))
        require(not original.get("Replace"), "pinned MCP source has Go module replacements")
        if mode == "candidate":
            command(["go", "mod", "edit", f"-replace={MODULE}={engine}"], work, env, 60)
            command(["go", "mod", "tidy"], work, env, 180)
        else:
            version = request["module_versions"]["engine"]
            require(VERSION.fullmatch(version) and re.fullmatch(r"v\d+\.\d+\.\d+", version),
                    "released mode requires a stable public engine version")
            tag = f"refs/tags/{version}"
            listing = git(source, "ls-remote", "--exit-code", ENGINE + ".git", tag, tag + "^{}")
            refs = dict((ref, sha) for sha, ref in (line.split("\t") for line in listing.splitlines()))
            require(tag in refs and refs.get(tag + "^{}", refs[tag]) == request["engine_sha"],
                    "public engine tag differs from request")
            command(["go", "mod", "tidy", "-diff"], work, env, 180)
            record = json.loads(command(["go", "mod", "download", "-json", f"{MODULE}@{version}"], work, env, 180))
            module_origin(record, request)
        env["GOFLAGS"] = (env.get("GOFLAGS", "").strip() + " -mod=readonly").strip()
        selected = json.loads(command(["go", "list", "-m", "-json", MODULE], work, env, 180))
        require(selected.get("Path") == MODULE, "TreeDB module is missing")
        if mode == "candidate":
            replacement = selected.get("Replace", {})
            require(replacement.get("Dir") and Path(replacement["Dir"]).resolve() == engine
                    and not replacement.get("Version"), "candidate module does not use pinned local engine")
        else:
            require(not selected.get("Replace") and selected.get("Version") == version,
                    "released TreeDB dependency selection differs from the engine version")
        yield work, env


def required_passes(logs):
    cases = {case: [] for case in TESTS.values()}
    for path in logs:
        with path.open() as stream:
            for line in stream:
                if not line.startswith("{"):
                    continue
                event = json.loads(line)
                case = event.get("Package"), event.get("Test")
                if case in cases and event.get("Action") in {"run", "pass", "skip", "fail"}:
                    cases[case].append(event["Action"])
    for name_id, case in TESTS.items():
        require(cases[case] == ["run", "pass"], f"mandatory {name_id} test did not run and pass: {cases[case]}")
    return dict.fromkeys(TESTS, "pass")


@contextmanager
def isolated_daemon(executable, flags, endpoint, env, log):
    endpoint.unlink(missing_ok=True)
    with log.open("w") as stream:
        args = [executable, "daemon", *flags, "--skip-initial-sync", "--no-watch", "--git-poll=0"]
        stream.write("+ " + " ".join(map(str, args)) + "\n")
        stream.flush()
        with subprocess.Popen(args, env=env, stdout=stream, stderr=subprocess.STDOUT,
                              start_new_session=True) as daemon:
            try:
                deadline = time.monotonic() + 30
                while True:
                    require(daemon.poll() is None and time.monotonic() < deadline, "daemon did not start")
                    with socket.socket(socket.AF_UNIX) as probe:
                        try:
                            probe.connect(str(endpoint))
                            break
                        except (FileNotFoundError, ConnectionRefusedError):
                            time.sleep(0.1)
                yield
                require(daemon.poll() is None, "daemon exited during symbol search")
            finally:
                require(daemon.poll() is None, "daemon exited before shutdown")
                os.killpg(daemon.pid, signal.SIGTERM)
                try:
                    require(daemon.wait(timeout=20) == 0, "daemon shutdown failed")
                except subprocess.TimeoutExpired:
                    os.killpg(daemon.pid, signal.SIGKILL)
                    daemon.wait()
                    raise


def persistent_search(work, env, out):
    with tempfile.TemporaryDirectory(prefix="mcp-index-") as scratch:
        sandbox = Path(scratch)
        executable = sandbox / BINARY
        command(["go", "build", "-trimpath", "-o", executable, f"./cmd/{BINARY}"],
                work, env, 600, out / "reopen-build.log")
        fixture = sandbox / "fixture"
        fixture.mkdir()
        git(fixture, "init", "-q")
        symbols = ("StableReleaseAlpha", "StableReleaseBeta")
        (fixture / "fixture.go").write_text(
            "package fixture\n\n" + "".join(f"func {symbol}() int {{ return 42 }}\n" for symbol in symbols))
        git(fixture, "add", "fixture.go")
        git(fixture, "-c", "user.name=Release fixture", "-c", "user.email=release@example.invalid",
            "-c", "core.hooksPath=/dev/null", "commit", "-qm", "index fixture")
        endpoint = sandbox / "mcp.sock"
        flags = ["--repo", fixture, "--data-dir", sandbox / "db", "--socket", endpoint,
                 "--no-github", "--embed-preset", "lexical"]
        command([executable, "sync", *flags, "--no-maintain"], sandbox, env, 60, out / "reopen-sync.log")
        results = {}
        for phase in ("before", "after"):
            hits = {}
            with isolated_daemon(executable, flags, endpoint, env, out / f"reopen-{phase}.log"):
                for symbol in symbols:
                    payload = json.dumps({"target": "symbol", "query": symbol, "defs_only": True})
                    query = ["curl", "--fail", "--silent", "--show-error", "--unix-socket", endpoint,
                             "--header", "Content-Type: application/json", "--data-binary", payload,
                             "http://localhost/cli/query"]
                    response = json.loads(command(query, sandbox, env, 20))
                    hits[symbol] = [
                        {key: hit[key] for key in ("name", "kind", "path", "start_line", "end_line")}
                        for hit in (response.get("hits") or [])
                        if hit.get("name") == symbol and hit.get("is_def")
                    ]
                    require(len(hits[symbol]) == 1 and hits[symbol][0]["path"] == "fixture.go",
                            f"missing or duplicate {symbol} after {phase} open")
            results[phase] = hits
        output_json(out / "reopen-symbols.json", results)
        require(results["before"] == results["after"], "search results changed across daemon restart")


def build_dashboard(work, env, log_dir=None):
    ci_log = (log_dir / "dashboard-ci.log") if log_dir is not None else None
    build_log = (log_dir / "dashboard-build.log") if log_dir is not None else None
    command(["npm", "--prefix", "web/dashboard", "ci", "--ignore-scripts", "--no-audit", "--no-fund"],
            work, env, 300, ci_log)
    command(["npm", "--prefix", "web/dashboard", "run", "build"],
            work, env, 300, build_log)
    dist_index = work / "internal" / "dashboard" / "dist" / "index.html"
    require(dist_index.is_file() and dist_index.stat().st_size > 0,
            "dashboard build did not produce non-empty internal/dashboard/dist/index.html")
    require(not git(work, "status", "--porcelain", "--", "internal/dashboard/dist"),
            "dashboard build left tracked git changes under internal/dashboard/dist")


def engine_suite(args, request):
    out = args.out
    out.mkdir()
    tests = {}
    try:
        with module_checkout(args.source, args.engine, request, args.mode) as (work, env):
            build_dashboard(work, env, out)
            command(["python3", "-B", "-m", "unittest", "discover", "-s",
                     "cmd/treedb-repo-mcp/codexbridge"], work, env, 120, out / "bridge.log")
            command(["go", "vet", "./..."], work, env, 720, out / "vet.log")
            logs = (out / "race-internal.jsonl", out / "race-cli.jsonl")
            for packages, flags, log in (
                (("./internal/...", "./pkg/...", "./skills/..."), ["-trimpath"], logs[0]),
                (("./cmd/...",), [], logs[1]),
            ):
                command(["go", "test", "-json", *flags, "-race", "-count=1", "-timeout=10m", *packages],
                        work, env, 1200, log)
            tests["race"] = "pass"
            mandatory = required_passes(logs)
            persistent_search(work, env, out)
            tests.update(mandatory)
    finally:
        output_json(out / "evidence.json", {"mode": args.mode, "tests": tests})


def run_identity():
    return {"run_id": int(os.environ["GITHUB_RUN_ID"]), "run_attempt": int(os.environ["GITHUB_RUN_ATTEMPT"])}


def write_archive(work, env, out, version, target):
    build_dashboard(work, env)
    os_name, arch = target.split("-")
    archive = out / name(version, target)
    with tempfile.TemporaryDirectory(prefix="mcp-build-") as temp:
        exe = Path(temp) / BINARY
        flags = f"-s -w -X github.com/{REPO}/internal/mcpserver.ServerVersion={version}"
        command(["go", "build", "-trimpath", "-buildvcs=true", "-ldflags", flags, "-o", exe, f"./cmd/{BINARY}"],
                work, dict(env, CGO_ENABLED="0", GOOS=os_name, GOARCH=arch), 900)
        if target == "linux-amd64":
            require(command([exe, "version"], work, env, 20).strip() == f"{BINARY} {version}", "wrong CLI version")
        command(["tar", "-czf", archive, "-C", temp, BINARY,
                 "-C", work, "README.md", "llms.txt", "LICENSE"], work, env, 45)
    return archive


def target_identity(request, mode, target, checksum):
    return dict(run_identity(), candidate_sha=request["consumer_shas"]["mcp"],
                engine_sha=request["engine_sha"], mode=mode, version=request["module_versions"]["mcp"],
                target=target, archive_sha256=checksum)


def build_target(args, request):
    args.out.mkdir()
    version = request["module_versions"]["mcp"]
    with module_checkout(args.source, args.engine, request, args.mode) as (work, env):
        archive = write_archive(work, env, args.out, version, args.target)
    checksum = digest(archive)
    check_archive(args.source, archive, args.target, checksum, request, args.mode)
    output_json(args.out / f"build-{args.target}.json", target_identity(request, args.mode, args.target, checksum))


def combine(args, request):
    validate_contract(request, args.engine)
    version = request["module_versions"]["mcp"]
    archives = {target: name(version, target) for target in TARGETS}
    require({p.name for p in args.artifacts.iterdir()} ==
            set(archives.values()) | {f"build-{target}.json" for target in TARGETS}, "archive matrix is incomplete")
    checksums = {}
    for target, filename in archives.items():
        archive = args.artifacts / filename
        checksum = digest(archive)
        metadata = json.loads((args.artifacts / f"build-{target}.json").read_text())
        require(metadata == target_identity(request, args.mode, target, checksum),
                f"wrong build identity for {filename}")
        check_archive(args.source, archive, target, checksum, request, args.mode)
        checksums[filename] = checksum
    native = json.loads(args.native.read_text(), object_pairs_hook=pairs)
    darwin = archives["darwin-arm64"]
    native_digest = check_native(native, request, darwin, checksums[darwin], **run_identity())

    args.out.mkdir()
    for filename in sorted(checksums):
        (args.out / filename).write_bytes((args.artifacts / filename).read_bytes())
    sums = args.out / "SHA256SUMS"
    sums.write_text("".join(f"{checksums[archive]}  {archive}\n" for archive in sorted(checksums)))
    tests = dict.fromkeys((*TARGETS, "embedded-module", "archive-checksums", "native-darwin-bridge"), "pass")
    output_json(args.out / "evidence.json", {
        "mode": args.mode, "tests": tests, "archive_sha256": checksums, "sha256sums_sha256": digest(sums),
        "native_smoke": native, "native_smoke_sha256": native_digest,
    })


def record(args, request):
    validate_contract(request, args.engine)
    if args.slot == "mcp-ui":
        args.out.mkdir()
        output_json(args.out / "evidence.json", {
            "mode": args.mode, "tests": dict.fromkeys(("pi-typecheck", "pi-tests", "dashboard"), "pass"),
        })
    artifacts = [arg for path in sorted(args.out.iterdir()) for arg in ("--artifact", path)]
    subprocess.run(
        [sys.executable, args.engine / ".github/release/a/contract.py", "receipt",
         "--request", args.request, "--slot", args.slot,
         "--tree-sha", git(args.source, "rev-parse", "HEAD^{tree}"),
         *artifacts, "--out", args.out / "receipt.json"], check=True, timeout=90,
    )


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "command", choices=("prepare", "validate", "engine", "build", "combine", "record", "pr-native-archive"))
    parser.add_argument("--source", required=True, type=Path)
    parser.add_argument("--engine", type=Path)
    parser.add_argument("--request", type=Path)
    parser.add_argument("--mode", choices=("candidate", "released"))
    parser.add_argument("--target", choices=TARGETS)
    parser.add_argument("--out", type=Path)
    parser.add_argument("--artifacts", type=Path)
    parser.add_argument("--native", type=Path)
    parser.add_argument("--slot", choices=("mcp-engine", "mcp-ui", "mcp-packaging"))
    args = parser.parse_args()
    try:
        args.source = args.source.resolve()
        if args.command == "prepare":
            prepare(args.source, args.request)
        elif args.command == "validate":
            validate_contract(read_request(args.request.read_text(), args.source), args.engine)
        elif args.command == "pr-native-archive":
            require(os.environ.get("GITHUB_EVENT_NAME") == "pull_request"
                    and git(args.source, "rev-parse", "HEAD") == os.environ.get("GITHUB_SHA"),
                    "PR fixture checkout does not match its workflow")
            args.out.mkdir()
            env = environment()
            env["GOFLAGS"] = "-mod=readonly"
            write_archive(args.source, env, args.out.resolve(), "v0.0.0-pr", "darwin-arm64")
        else:
            args.out = args.out.resolve()
            args.engine = args.engine.resolve()
            request = read_request(args.request.read_text(), args.source)
            {"engine": engine_suite, "build": build_target, "combine": combine,
             "record": record}[args.command](args, request)
    except (ValueError, KeyError, OSError, AttributeError, TypeError, subprocess.SubprocessError) as error:
        sys.exit(f"MCP qualification: {error}")


if __name__ == "__main__":
    main()
