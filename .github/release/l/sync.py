"""Reconcile a qualified engine release without moving an existing tag."""
from contextlib import contextmanager
from io import BytesIO
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import time

from urllib.error import URLError
from urllib.request import urlopen
from zipfile import ZipFile

ENGINE = "tree-db/treedb"
REPO = "tree-db/treedb-repo-mcp"
SLOTS = ("mcp-engine", "mcp-ui", "mcp-packaging")
CHECKS = ("install-idempotent", "four-hooks", "session-routing", "active-reminder",
          "no-idle-broadcast", "no-replayed-direct", "single-armed-direct", "service-removal")
TARGETS = ("darwin_amd64", "darwin_arm64", "linux_amd64", "linux_arm64")
CONTRACT = "180fc0a998983ecbada3f16d6239fe227afd456b5de6a375a3581f842bdc1bdd"
LEGACY_CONTRACTS = frozenset({
    "afbddbab883ac5c7a258291c63108cb00e93b21ec8a6bfc8955acdb671491147",
})
TAG = r"v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)"
SHA = r"[0-9a-f]{40}"


def require(ok, message):
    if not ok:
        raise ValueError(message)


def stable(tag):
    match = re.fullmatch(TAG, tag)
    require(match, "stable semver required")
    return tuple(map(int, match.groups()))


def patch(last, first):
    if last is None:
        stable(first)
        return first
    major, minor, number = stable(last)
    return f"v{major}.{minor}.{number + 1}"


def protected(rulesets, app):
    create_rules = set()
    fixed_rules = set()
    omitted = False
    for idx, rule in enumerate(rulesets):
        if (rule.get("target") != "tag" or rule.get("enforcement") != "active" or
                rule.get("conditions", {}).get("ref_name") != {"include":["refs/tags/v*"], "exclude":[]}):
            continue
        types = {r["type"] for r in rule["rules"]}
        if "bypass_actors" not in rule:
            omitted = True
            if "creation" in types and not ({"deletion", "update"} & types):
                create_rules.add(idx)
            if {"deletion", "update"} <= types and "creation" not in types:
                fixed_rules.add(idx)
        else:
            actors = rule["bypass_actors"]
            if ("creation" in types and actors ==
                    [{"actor_id":app, "actor_type":"Integration", "bypass_mode":"always"}]):
                create_rules.add(idx)
            if {"deletion", "update"} <= types and actors == []:
                fixed_rules.add(idx)
    distinct = any(c != f for c in create_rules for f in fixed_rules)
    require(app > 0 and distinct, "missing exclusive creation or immutable tag protections")
    if omitted:
        print("Note: ruleset bypass_actors omitted by administration:read token; verified via owner/runbook gate", flush=True)


def command(*args, data=None, cwd=None):
    return subprocess.check_output(args, input=data, timeout=180, cwd=cwd)


def api(repo, path, body=None, optional=False):
    # Only a confirmed 404 can mean absent. Never interpret rate limits as a missing tag.
    args = ["gh", "api", "--hostname", "github.com", f"repos/{repo}/{path}"]
    if body is not None:
        args.extend(["--input", "-"])
    result = subprocess.run(args, input=json.dumps(body).encode() if body is not None else None,
                            stdout=subprocess.PIPE, timeout=60)
    if result.returncode and optional and json.loads(result.stdout).get("status") == "404":
        return None
    result.check_returncode()
    return json.loads(result.stdout) if result.stdout else None


def releases(repo):
    for page in range(1, 11):
        batch = api(repo, f"releases?per_page=100&page={page}")
        for release in batch:
            if not release["draft"] and not release["prerelease"] and re.fullmatch(TAG, release["tag_name"]):
                yield release
        if len(batch) < 100:
            return
    raise ValueError("release scan exceeds bound")


def asset(repo, release, name):
    files = [f for f in release["assets"] if f["name"] == name]
    require(len(files) == 1 and files[0]["state"] == "uploaded", f"missing asset {name}")
    f = files[0]
    require(0 < f["size"] <= 256 * 1024 * 1024, "invalid asset size")
    content = command("gh", "api", "--hostname", "github.com", "-H", "Accept: application/octet-stream",
                      f"repos/{repo}/releases/assets/{int(f['id'])}")
    require(len(content) == f["size"] and f["digest"] == "sha256:" + sha256(content),
            "release digest mismatch")
    return content


def sha256(data):
    return hashlib.sha256(data).hexdigest()


def verifier(sha, directory):
    require(re.fullmatch("[0-9a-f]{40}", sha), "invalid source")
    def read(path):
        return command("gh", "api", "--hostname", "github.com", "-H",
                       "Accept: application/vnd.github.raw+json",
                       f"repos/{ENGINE}/contents/.github/{path}?ref={sha}")
    code = read("release/a/contract.py")
    require(sha256(code) in (LEGACY_CONTRACTS | {CONTRACT}), "review and repin upstream contract")
    path = directory / "contract.py"
    path.write_bytes(code)
    import importlib.util
    spec = importlib.util.spec_from_file_location("release_contract", path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    policy = read("release-policy.json").replace(b"\r\n", b"\n")
    return module, module.parse_json(policy), sha256(policy)


@contextmanager
def reader():
    previous = os.environ["GH_TOKEN"]
    os.environ["GH_TOKEN"] = os.environ["QUALIFICATION_READ_TOKEN"]
    try:
        yield
    finally:
        os.environ["GH_TOKEN"] = previous


@reader()
def proof(release, directory):
    tag = release["tag_name"]
    sha = target(ENGINE, tag)
    c, policy, digest = verifier(sha, directory)
    bundle = c.parse_json(asset(ENGINE, release, "release-proof.json"))
    require(set(bundle) == {"request", "runs"} and
            set(bundle["runs"]) == set(policy["phases"]["pre-tag"] + policy["phases"]["post-tag"]),
            "engine release proof contains missing or extra run pins")
    original = bundle["request"]
    c.check_request(original, digest)
    require(original["engine_sha"] == sha and original["module_versions"]["engine"] == tag,
            "engine tag and request disagree")
    for phase in ("pre-tag", "post-tag"):
        result = c.verify(policy, phase, original, bundle["runs"], c.GitHub())
        require(result["passed"], str(result["errors"]))
    return c, policy, original, bundle["runs"]["consumer-cold"]


def interrupted(release):
    match = re.fullmatch(r"Qualified against TreeDB (v[0-9]+\.[0-9]+\.[0-9]+)\.", release.get("body") or "")
    return match[1] if match else None


def version_order(v):
    return (*stable(v.split("-", 1)[0]), "-" not in v)


def pins():
    return {"treedb.dev": "engine"}


def modules(request):
    original = json.loads(command("go", "mod", "edit", "-json"))
    require(not original.get("Replace"), "unexpected replace directive")
    current = {r["Path"]:r["Version"] for r in original["Require"]}
    for module, key in pins().items():
        tag = request["module_versions"][key]
        stable(tag)
        require(version_order(current[module]) <= version_order(tag), "dependency downgrade")
        command("go", "mod", "edit", f"-require={module}@{tag}")
    command("go", "mod", "tidy")
    result = json.loads(command("go", "mod", "edit", "-json"))
    require(not result.get("Replace"), "leaked replacement")
    def fixed(doc):
        return {**doc, "Require": [r for r in doc["Require"] if not r.get("Indirect") and r["Path"] not in pins()]}
    require(fixed(result) == fixed(original), "unrelated direct dependency or module edit")
    command("go", "mod", "tidy", "-diff")
    for module, key in pins().items():
        selected = json.loads(command("go", "list", "-mod=readonly", "-m", "-json", module))
        require(selected["Version"] == request["module_versions"][key] and "Replace" not in selected,
                "unexpected effective version")
    changes = command("git", "status", "--porcelain").decode().splitlines()
    require(all(line in (" M go.mod", " M go.sum") for line in changes), "unexpected worktree change")
    return bool(changes)


def propose(tag):
    branch = f"automation/treedb-{tag}"
    head = f"tree-db:{branch}"
    prs = api(REPO, f"pulls?state=open&head={head}&base=main")
    title = f"Update TreeDB to {tag}"
    if not prs:
        command("git", "switch", "-c", branch)
        command("git", "add", "go.mod", "go.sum")
        command("git", "-c", "user.name=TreeDB sync", "-c", "user.email=sync@treedb.dev",
                "commit", "-m", title)
        payload = command("gh", "auth", "token").strip()
        import base64
        auth = base64.b64encode(b"x-access-token:" + payload).decode()
        env = dict(os.environ, GIT_CONFIG_COUNT="1", GIT_CONFIG_KEY_0="http.https://github.com/.extraheader",
                   GIT_CONFIG_VALUE_0="AUTHORIZATION: basic " + auth)
        prior = api(REPO, f"git/ref/heads/{branch}", optional=True)
        if prior:
            commit = api(REPO, f"git/commits/{prior['object']['sha']}")
            require(commit["tree"]["sha"] == command("git","rev-parse","HEAD^{tree}").decode().strip()
                    and [p["sha"] for p in commit["parents"]] == [os.environ["GITHUB_SHA"]],
                    "unexpected topic branch, review manually")
        else:
            subprocess.run(["git", "push", "origin", f"HEAD:refs/heads/{branch}"], env=env, timeout=120, check=True)
        prs = [api(REPO, "pulls", {"base":"main", "head":branch, "title":title,
                                   "body":"Review the module pins and required CI before merging. Reconciliation resumes on main."})]
    require(len(prs) == 1 and prs[0]["head"]["repo"]["full_name"] == REPO, "ambiguous update PR")
    print("Waiting for reviewed merge", prs[0]["html_url"])
    # Never use the CLI merge fallback, which could merge immediately.
    if os.getenv("REVIEWED_AUTO_MERGE") == "true" and not prs[0].get("auto_merge"):
        require(api(REPO, "branches/main")["protected"], "main must require reviewed updates")
        query = "mutation($id:ID!){enablePullRequestAutoMerge(input:{pullRequestId:$id,mergeMethod:SQUASH}){clientMutationId}}"
        command("gh","api","graphql","-f","query="+query,"-f","id="+prs[0]["node_id"])


def target(repo, tag):
    stable(tag)
    ref = api(repo, f"git/ref/tags/{tag}", optional=True)
    if ref is None:
        return None
    require(ref["ref"] == f"refs/tags/{tag}", "wrong tag ref")
    obj = ref["object"]
    if repo == ENGINE and obj["type"] == "tag":
        obj = api(repo, f"git/tags/{obj['sha']}")["object"]
    require(obj["type"] == "commit" and re.fullmatch(SHA, obj["sha"]), "unexpected tag target")
    return obj["sha"]


def canonical(doc):
    return json.dumps(doc, sort_keys=True, separators=(",", ":")).encode()


def pin(run_id, attempt):
    require(type(run_id) is int and type(attempt) is int and run_id > 0 and attempt > 0,
            "invalid run pin")
    return {"run_id": run_id, "run_attempt": attempt}


def match_run(run, identity, workflow, sha, events):
    path = f".github/workflows/{workflow}"
    require(all(run[k] == v for k, v in identity.items() if k != "run_id")
            and run["id"] == identity["run_id"] and run["head_branch"] == "main"
            and run["head_sha"] == sha and run["path"] in (path, path + "@refs/heads/main")
            and run["event"] in events and run["repository"]["full_name"] == REPO
            and run["head_repository"]["full_name"] == REPO, f"wrong run or attempt for {workflow}")
    return run


def exact_run(identity, workflow, sha, events):
    return match_run(api(REPO, f"actions/runs/{identity['run_id']}"), identity, workflow, sha, events)


def jobs_passed(identity, sha, *names):
    base = f"actions/runs/{identity['run_id']}/attempts/{identity['run_attempt']}"
    doc = api(REPO, f"{base}/jobs?per_page=100")
    require(doc["total_count"] == len(doc["jobs"]), "truncated job list")
    for name in names:
        jobs = [j for j in doc["jobs"] if j["name"] == name]
        require(len(jobs) == 1, f"missing or duplicate {name} job")
        job = jobs[0]
        require(job["head_sha"] == sha and job["run_attempt"] == identity["run_attempt"]
                and job["run_id"] == identity["run_id"] and job["status"] == "completed"
                and job["conclusion"] == "success", f"required job {name} did not pass")


def application_ci(sha):
    doc = api(REPO, f"actions/workflows/ci.yml/runs?head_sha={sha}&branch=main&event=push&per_page=100")
    require(doc["total_count"] == len(doc["workflow_runs"]) == 1, "missing or ambiguous main CI run")
    run = doc["workflow_runs"][0]
    identity = pin(run["id"], run["run_attempt"])
    fresh = exact_run(identity, "ci.yml", sha, {"push"})
    require(fresh["status"] == "completed" and fresh["conclusion"] == "success", "main CI is not green")
    jobs_passed(identity, sha, "test", "pi-treedb", "dashboard")
    return identity


def verify_native(evidence, assets, identity, version):
    report = evidence.get("native_smoke")
    require(isinstance(report, dict), "missing native bridge report")
    archive = f"treedb-repo-mcp_{version}_darwin_arm64.tar.gz"
    expected = {"candidate_sha": identity["sha"], "version": version, "archive": archive,
                "archive_sha256": assets[archive], "target": "darwin-arm64",
                "run_id": identity["run_id"], "run_attempt": identity["run_attempt"],
                "tests": dict.fromkeys(CHECKS, "pass")}
    digest = sha256(canonical(report))
    require(report == expected and evidence.get("native_smoke_sha256") == digest,
            "native bridge report identity or digest mismatch")
    return digest


def compare_assets(expected, actual):
    require(all(expected.get(name) == digest and digest for name, digest in actual.items()),
            "published asset conflict")
    return sorted(expected.keys() - actual.keys())


def archive_bytes(result, github):
    path = f"/repos/{REPO}/actions/artifacts/{result['artifact_id']}"
    meta = github.json(path)
    require(meta["digest"] == result["artifact_digest"] and not meta["expired"]
            and 0 < meta["size_in_bytes"] <= 256 * 1024 * 1024, "artifact metadata changed")
    data = github.download(path + "/zip", meta["size_in_bytes"])
    require("sha256:" + sha256(data) == result["artifact_digest"], "artifact archive changed")
    return data


@reader()
def bundle(c, policy, plan, out=None):
    request, runs = plan["request"], plan["runs"]
    qualified = runs["mcp-packaging"]
    require(all(runs[slot] == qualified for slot in SLOTS), "mixed qualification run attempts")
    github = c.GitHub()
    for slot in SLOTS:
        result = c.verify_slot(dict(policy["slots"][slot], mode="released", run_conclusions=["success"]),
                               runs[slot], request, slot, github, policy)
    version = request["module_versions"]["mcp"]
    assets = result["assets"]
    expected = {f"treedb-repo-mcp_{version}_{t}.tar.gz" for t in TARGETS}
    require(set(assets) == expected, "wrong qualified targets")
    with ZipFile(BytesIO(archive_bytes(result, github))) as archive:
        require(set(archive.namelist()) == expected | {"SHA256SUMS", "receipt.json", "evidence.json"},
                "unexpected qualification contents")
        files = {name: archive.read(name) for name in expected | {"SHA256SUMS"}}
        evidence = c.parse_json(archive.read("evidence.json"))
    require(assets == {name: sha256(files[name]) for name in expected}
            and evidence["mode"] == "released" and evidence["archive_sha256"] == assets
            and evidence["sha256sums_sha256"] == sha256(files["SHA256SUMS"]), "archive digest mismatch")
    native = verify_native(evidence, assets, dict(qualified, sha=request["consumer_shas"]["mcp"]), version)
    files["release-manifest.json"] = canonical(
        {"schema_version": 1, "request": request, "repository": REPO,
         "commit": request["consumer_shas"]["mcp"], "tag": version}) + b"\n"
    if out is not None:
        out.mkdir(exist_ok=True)
        for name, data in files.items():
            (out / name).write_bytes(data)
    return {name: sha256(data) for name, data in files.items()}, native


def live_main():
    sha = os.environ["GITHUB_SHA"]
    require(os.environ["GITHUB_REPOSITORY"] == REPO and os.environ["GITHUB_REF"] == "refs/heads/main"
            and os.environ["GITHUB_WORKFLOW_SHA"] == sha == api(REPO, "commits/main")["sha"],
            "wrong repository or stale main commit")
    return sha


def protect_tag():
    index = api(REPO, "rulesets?per_page=100")
    require(len(index) < 100, "truncated ruleset listing")
    protected([api(REPO, f"rulesets/{int(r['id'])}") for r in index
               if r["target"] == "tag" and r["source"] == REPO], int(os.environ["WRITER_ID"]))


def pi_tree(sha):
    tree = api(REPO, f"git/commits/{sha}")["tree"]["sha"]
    for component in ("packages", "pi-treedb"):
        result = api(REPO, f"git/trees/{tree}")
        require(not result["truncated"], "unknown Pi tree status")
        entry = [e for e in result["tree"] if e["path"] == component]
        if not entry:
            return None
        require(len(entry) == 1 and entry[0]["type"] == "tree", "unexpected Pi tree")
        tree = entry[0]["sha"]
    return tree


def check_clearance(base, sha, scope_changed, comment):
    if scope_changed:
        require(comment and comment["author_association"] in {"OWNER", "MEMBER", "COLLABORATOR"}
                and comment["issue_url"] == f"https://api.github.com/repos/{REPO}/issues/556"
                and comment["body"] == f"Clear MCP release hold #556 for packages/pi-treedb: {base}..{sha}.",
                "Pi package release hold #556 requires exact recorded clearance")


def hold(sha, base):
    setting = api(REPO, "actions/variables/TREEDB_RELEASE_ENABLED", optional=True)
    require(setting and setting["value"] == "true", "MCP release held")
    # An absent previous stable baseline means publishing the entire package scope.
    start = target(REPO, base) if base else "0" * 40
    require(start, "missing previous stable tag")
    changed = (pi_tree(start) if base else None) != pi_tree(sha)
    comment = None
    if changed:
        setting = api(REPO, "actions/variables/MCP_PI_RELEASE_CLEARANCE_COMMENT", optional=True)
        if setting:
            candidate = setting["value"]
            require(re.fullmatch(r"[1-9][0-9]*", candidate), "invalid Pi hold clearance comment ID")
            comment = api(REPO, f"issues/comments/{candidate}", optional=True)
    check_clearance(start, sha, changed, comment)


def with_hold(sha, base):
    # The read-only app can read live repository variables and the signed-in issue record.
    with reader():
        hold(sha, base)


def original_release(tag, folder):
    stable(tag)
    with reader():
        upstream = api(ENGINE, f"releases/tags/{tag}")
    require(not upstream["draft"] and not upstream["prerelease"] and upstream["tag_name"] == tag,
            "upstream release is not stable and public")
    return proof(upstream, folder)


def existing_release(tag, engine, sha):
    stable(tag)
    release = api(REPO, f"releases/tags/{tag}", optional=True)
    if release:
        require(release["tag_name"] == tag and not release["draft"] and not release["prerelease"]
                and interrupted(release) == engine and target(REPO, tag) == sha, "public release collision")
    return release


def observed(release):
    if release is None:
        return {}
    names = [f["name"] for f in release["assets"]]
    require(len(names) == len(set(names)), "duplicate release assets")
    return {name: sha256(asset(REPO, release, name)) for name in names}


def report_result(release):
    print(release["html_url"], flush=True)
    return release


SYNC_EVENTS = {"workflow_dispatch", "repository_dispatch", "schedule"}


def read_plan(identity, sha):
    run = exact_run(identity, "sync-treedb.yml", sha, SYNC_EVENTS)
    require(run["status"] != "completed" or run["conclusion"] in {"success", "failure", "cancelled"},
            "authorization run ended unexpectedly")
    jobs_passed(identity, sha, "authorize")
    github = new_github()
    base = f"/repos/{REPO}/actions/runs/{identity['run_id']}"
    name = f"mcp-authorization-{identity['run_attempt']}"
    listed = github.json(f"{base}/artifacts?name={name}&per_page=100")
    require(listed["total_count"] == len(listed["artifacts"]) == 1, "missing authorization artifact")
    meta = listed["artifacts"][0]
    require(meta["name"] == name and meta["workflow_run"]["id"] == identity["run_id"]
            and meta["workflow_run"]["head_sha"] == sha and 0 < meta["size_in_bytes"] <= 65536,
            "wrong authorization artifact source")
    listed_proof = {"artifact_id": int(meta["id"]), "artifact_digest": meta["digest"]}
    with ZipFile(BytesIO(archive_bytes(listed_proof, github))) as archive:
        require(archive.namelist() == ["authorization.json"]
                and archive.getinfo("authorization.json").file_size <= 65536,
                "invalid authorization artifact")
        plan = json.loads(archive.read("authorization.json"))
    require(plan["authorization"] == identity and plan["request"]["consumer_shas"]["mcp"] == sha,
            "authorization identity differs")
    return plan


def new_github():
    # Authorization artifacts are small; the caller provides the exact REST metadata size.
    class GitHub:
        def json(self, path):
            return api(REPO, path.removeprefix(f"/repos/{REPO}/"))

        def download(self, path, size):
            require(path.startswith(f"/repos/{REPO}/actions/artifacts/"), "invalid artifact path")
            data = command("gh", "api", "--hostname", "github.com", path)
            require(len(data) == size, "authorization artifact size changed")
            return data

    return GitHub()


def try_historical(sha, engine, version):
    result = api(REPO, f"actions/workflows/sync-treedb.yml/runs?head_sha={sha}&branch=main&per_page=100")
    require(result["total_count"] == len(result["workflow_runs"]), "authorization search exceeds bound")
    for run in result["workflow_runs"]:
        identity = pin(run["id"], run["run_attempt"])
        name = f"mcp-authorization-{identity['run_attempt']}"
        meta = api(REPO, f"actions/runs/{identity['run_id']}/artifacts?name={name}&per_page=100")
        if meta["total_count"] == 0:
            continue
        plan = read_plan(identity, sha)
        requested = plan["request"]["module_versions"]
        if requested["engine"] == engine and requested["mcp"] == version:
            return plan
    raise ValueError("existing tag has no successful immutable bundle authorization")


def recheck(plan, folder, out=None):
    request = plan["request"]
    sha = request["consumer_shas"]["mcp"]
    tag = request["module_versions"]["engine"]
    c, policy, original, cold = original_release(tag, folder)
    c.check_request(request, original["policy_sha256"])
    expected = json.loads(json.dumps(original))
    expected["consumer_shas"]["mcp"] = sha
    expected["module_versions"]["mcp"] = request["module_versions"]["mcp"]
    require(request == expected and cold == plan["runs"]["consumer-cold"],
            "engine release identity or post-tag evidence changed")
    require(plan["ci"] == application_ci(sha), "application CI attempt changed")
    assets, native = bundle(c, policy, plan, out)
    require(plan["assets"] == assets and plan["native_smoke_sha256"] == native, "qualified bundle changed")
    with_hold(sha, plan["base"])
    return c, policy, original


def wait_run(identity, workflow, sha, limit=1800):
    deadline = time.monotonic() + limit
    while True:
        run = exact_run(identity, workflow, sha, {"workflow_dispatch"})
        if run["status"] == "completed":
            require(run["conclusion"] == "success", f"failed: {run['html_url']}")
            return
        require(time.monotonic() < deadline, f"timed out waiting for {run['html_url']}")
        time.sleep(20)


def dispatch(workflow, inputs, sha):
    response = api(REPO, f"actions/workflows/{workflow}/dispatches",
                   {"ref": "main", "return_run_details": True, "inputs": inputs})
    identity = pin(response["workflow_run_id"], 1)
    run = exact_run(identity, workflow, sha, {"workflow_dispatch"})
    print(run["html_url"], flush=True)
    return identity


def local_pin():
    doc = json.loads(command("go", "mod", "edit", "-json"))
    require(not doc.get("Replace"), "unexpected replace directive")
    return next(row["Version"] for row in doc["Require"] if row["Path"] == "treedb.dev")


def upstream_next(requested, current, known, resumable):
    if requested:
        stable(requested)
        require(requested in resumable or version_order(requested) >= version_order(current), "dependency downgrade")
    with reader():
        candidates = list(releases(ENGINE))
    pending = [r["tag_name"] for r in candidates if
               (not requested or r["tag_name"] == requested)
               and (r["tag_name"] in resumable or version_order(r["tag_name"]) >= version_order(current))
               and any(f["name"] == "release-proof.json" for f in r["assets"])
               and r["tag_name"] not in known]
    if requested and not pending and requested not in known:
        raise ValueError("requested stable engine release is unavailable or lacks proof")
    return min(pending, key=stable, default=None)


def publication_status(release, record, expected=None):
    require(set(record) == {"schema_version", "manifest_sha256", "assets", "runs", "publisher", "attempt"}
            and type(record["schema_version"]) is int and record["schema_version"] == 1
            and record["manifest_sha256"] == record["assets"]["release-manifest.json"],
            "invalid publication record")
    identity = pin(record["publisher"], record["attempt"])
    require(record["runs"]["mcp-release"] == identity and
            set(record["runs"]) == set(SLOTS) | {"consumer-cold", "mcp-release"},
            "wrong publication identity")
    version = release["tag_name"]
    sha = target(REPO, version)
    run = exact_run(identity, "release.yml", sha, {"workflow_dispatch"})
    require(run["status"] == "completed" and run["conclusion"] == "success", "publication run is not green")
    jobs_passed(identity, sha, "mcp-release")
    actual = observed(release)
    actual.pop("publication.json", None)
    require(not compare_assets(record["assets"], actual), "published assets are incomplete")
    require(expected is None or record == expected, "conflicting publication record")
    return identity


def output(**values):
    with open(os.environ["GITHUB_OUTPUT"], "a") as stream:
        for key, value in values.items():
            print(f"{key}={value}", file=stream)


def callback_tag(requested, complete):
    if requested:
        return requested if requested in complete else None
    return max(complete, key=stable, default=None)


def prepare(folder):
    sha = live_main()
    current = local_pin()
    all_releases = list(releases(REPO))
    ordered = sorted((r["tag_name"] for r in all_releases), key=stable)
    managed = {}
    complete = {}
    requested = os.environ.get("ENGINE_TAG", "")
    for release in all_releases:
        engine = interrupted(release)
        if engine:
            require(engine not in managed, "duplicate MCP release for one engine")
            managed[engine] = release
            if version_order(engine) >= version_order(current) and (
                    not requested or requested == engine) and any(
                    f["name"] == "publication.json" for f in release["assets"]):
                record = json.loads(asset(REPO, release, "publication.json"))
                publication_status(release, record)
                complete[engine] = release
    resumable = {engine for engine, release in managed.items()
                 if all(f["name"] != "publication.json" for f in release["assets"])}
    engine = upstream_next(requested, current, complete, resumable)
    if not engine:
        completed = callback_tag(requested, complete)
        if completed:
            report_result(complete[completed])
            output(completed=completed)
        print("No outstanding qualified engine release", flush=True)
        return

    published = managed.get(engine)
    version = published["tag_name"] if published else patch(ordered[-1] if ordered else None,
                                                             os.environ.get("FIRST_STABLE", ""))
    prior = [tag for tag in ordered if stable(tag) < stable(version)]
    base = prior[-1] if prior else None
    tagged = target(REPO, version)
    if tagged:
        plan = try_historical(tagged, engine, version)
        require(plan["base"] == base, "previous stable release changed")
        recheck(plan, folder)
        output(recover="true")
    else:
        with_hold(sha, base)
        c, policy, original, cold = original_release(engine, folder)
        request = json.loads(json.dumps(original))
        request["consumer_shas"]["mcp"] = sha
        request["module_versions"]["mcp"] = version
        c.check_request(request, original["policy_sha256"])
        if modules(request):
            live_main()
            with_hold(sha, base)
            propose(engine)
            return
        ci = application_ci(sha)
        qualification = dispatch("qualify-engine.yml", {"mode": "released", "request": canonical(request).decode()}, sha)
        wait_run(qualification, "qualify-engine.yml", sha, 2400)
        plan = {"request": request, "base": base, "ci": ci,
                "runs": {**dict.fromkeys(SLOTS, qualification), "consumer-cold": cold}}
        plan["assets"], plan["native_smoke_sha256"] = bundle(c, policy, plan)
        live_main()
    (folder / "ready.json").write_bytes(canonical(plan))
    output(ready="true")


def authorize(folder):
    plan = json.loads((folder / "ready.json").read_bytes())
    sha = live_main()
    require("authorization" not in plan and plan["request"]["consumer_shas"]["mcp"] == sha,
            "unexpected authorization source")
    recheck(plan, folder)
    plan["authorization"] = pin(int(os.environ["GITHUB_RUN_ID"]), int(os.environ["GITHUB_RUN_ATTEMPT"]))
    (folder / "authorization.json").write_bytes(canonical(plan))


def promotion_title(engine, identity):
    return f"Promote MCP {engine} from sync {identity['run_id']}/{identity['run_attempt']}"


def release_run(plan):
    request, identity = plan["request"], plan["authorization"]
    sha = request["consumer_shas"]["mcp"]
    engine = request["module_versions"]["engine"]
    listed = api(REPO, f"actions/workflows/release.yml/runs?head_sha={sha}&branch=main"
                 "&event=workflow_dispatch&per_page=100")
    require(listed["total_count"] == len(listed["workflow_runs"]), "publication run search exceeds bound")
    found = [r for r in listed["workflow_runs"] if r["display_title"] == promotion_title(engine, identity)]
    require(len(found) <= 1, "conflicting release runs")
    if not found:
        require(live_main() == sha, "original source must be current main to dispatch promotion")
        return dispatch("release.yml", {"engine_tag": engine, "authorization_run": str(identity["run_id"]),
                                       "authorization_attempt": str(identity["run_attempt"])}, sha)
    run = found[0]
    latest = pin(run["id"], run["run_attempt"])
    exact_run(latest, "release.yml", sha, {"workflow_dispatch"})
    if run["status"] == "completed" and run["conclusion"] != "success":
        require(latest["run_attempt"] < 3, "promotion retry limit reached")
        api(REPO, f"actions/runs/{latest['run_id']}/rerun", {})
        latest["run_attempt"] += 1
        deadline = time.monotonic() + 90
        while api(REPO, f"actions/runs/{latest['run_id']}")["run_attempt"] < latest["run_attempt"]:
            require(time.monotonic() < deadline, "promotion rerun was not scheduled")
            time.sleep(5)
    return latest


def prepared_authorization(folder):
    ready = json.loads((folder / "ready.json").read_bytes())
    sha = ready["request"]["consumer_shas"]["mcp"]
    identity = ready.get("authorization") or pin(int(os.environ["GITHUB_RUN_ID"]),
                                                 int(os.environ["GITHUB_RUN_ATTEMPT"]))
    plan = read_plan(identity, sha)
    require(dict(ready, authorization=identity) == plan, "authorization disagrees with prepared plan")
    return ready, plan, sha


def stage(folder):
    ready, plan, sha = prepared_authorization(folder)
    version = plan["request"]["module_versions"]["mcp"]
    current = target(REPO, version)
    require(current is None or current == sha, "tag already points to another commit")
    if current is None:
        require(live_main() == sha and "authorization" not in ready, "dispatch needs current authorization")
        recheck(plan, folder)
        (folder / "staged.json").write_bytes(canonical(release_run(plan)))


def promote(folder):
    ready, plan, sha = prepared_authorization(folder)
    recheck(plan, folder)
    version = plan["request"]["module_versions"]["mcp"]
    current = target(REPO, version)
    staged = folder / "staged.json"
    scheduled = json.loads(staged.read_bytes()) if staged.exists() else None
    if current is None:
        require(scheduled and live_main() == sha and "authorization" not in ready,
                "ref creation requires current authorization and a pinned promotion run")
        exact_run(scheduled, "release.yml", sha, {"workflow_dispatch"})
        protect_tag()
        with_hold(sha, plan["base"])
        api(REPO, "git/refs", {"ref": f"refs/tags/{version}", "sha": sha})
    require(target(REPO, version) == sha, "tag does not identify the qualified source")
    (folder / "promotion.json").write_bytes(canonical({"plan": plan, "release_run": scheduled}))


def publication_assets(plan, release, allow_record=False):
    actual = observed(release)
    if allow_record:
        actual.pop("publication.json", None)
    return compare_assets(plan["assets"], actual)


def publish(folder):
    sha = os.environ["GITHUB_SHA"]
    require(os.environ["GITHUB_REPOSITORY"] == REPO and os.environ["GITHUB_REF"] == "refs/heads/main"
            and sha == os.environ["GITHUB_WORKFLOW_SHA"] and os.environ["GITHUB_EVENT_NAME"] == "workflow_dispatch",
            "wrong promotion source")
    identity = pin(int(os.environ["AUTHORIZATION_RUN"]), int(os.environ["AUTHORIZATION_ATTEMPT"]))
    plan = read_plan(identity, sha)
    request = plan["request"]
    engine, version = (request["module_versions"][k] for k in ("engine", "mcp"))
    require(engine == os.environ["ENGINE_TAG"], "engine input differs from authorization")
    # The protected writer waits for the dispatch to resolve to this SHA before creating the ref.
    deadline = time.monotonic() + 300
    while (current := target(REPO, version)) is None:
        require(time.monotonic() < deadline, "protected writer did not create the authorized tag")
        time.sleep(10)
    require(current == sha, "immutable MCP tag differs from authorization")
    result = folder / "result"
    c, _, _ = recheck(plan, folder, result)
    release = existing_release(version, engine, sha)
    missing = publication_assets(plan, release)
    if not release:
        with_hold(sha, plan["base"])
        require(target(REPO, version) == sha, "authorized MCP tag no longer present")
        api(REPO, "releases", {"tag_name": version, "target_commitish": sha, "name": version,
                              "body": f"Qualified against TreeDB {engine}."})
    for name in missing:
        with_hold(sha, plan["base"])
        require(target(REPO, version) == sha, "authorized MCP tag no longer present")
        command("gh", "release", "upload", version, str(result / name), "-R", REPO)
    release = existing_release(version, engine, sha)
    require(release and not publication_assets(plan, release), "could not verify all published assets")
    report_result(release)
    c.write(request, folder / "request.json")
    c.write({"mode": "released", "tests": {"release-outputs": "pass"}, "runs": plan["runs"],
             "authorization": identity, "application_ci": plan["ci"],
             "native_smoke_sha256": plan["native_smoke_sha256"], "url": release["html_url"]},
            result / "evidence.json")
    args = ["receipt", "--request", str(folder / "request.json"), "--tree-sha",
            command("git", "rev-parse", "HEAD^{tree}").decode().strip(), "--slot", "mcp-release",
            "--out", str(result / "receipt.json")]
    for file in sorted(result.iterdir()):
        args.extend(["--artifact", str(file)])
    command(sys.executable, "-B", str(folder / "contract.py"), *args)


def verify_public_module(version, sha):
    url = f"https://proxy.golang.org/github.com/{REPO}/@v/{version}.info"
    for delay in (0, 10, 30, 60):
        time.sleep(delay)
        try:
            with urlopen(url, timeout=20) as reply:
                info = json.loads(reply.read(16385))
        except (URLError, TimeoutError):
            continue
        origin = info.get("Origin") or {}
        require(info["Version"] == version and origin.get("Hash") == sha
                and origin.get("URL") == f"https://github.com/{REPO}"
                and origin.get("VCS") == "git" and origin.get("Ref", f"refs/tags/{version}") == f"refs/tags/{version}",
                "published Go module does not identify the authorized tag")
        return
    raise ValueError("published Go module unavailable after bounded retries")


def finalize(folder):
    promotion = json.loads((folder / "promotion.json").read_bytes())
    plan = promotion["plan"]
    request = plan["request"]
    sha = request["consumer_shas"]["mcp"]
    engine, version = (request["module_versions"][k] for k in ("engine", "mcp"))
    require(target(REPO, version) == sha and plan == read_plan(plan["authorization"], sha),
            "tag or authorization changed")
    c, policy, original = recheck(plan, folder)
    identity = promotion["release_run"] or release_run(plan)
    wait_run(identity, "release.yml", sha)
    pins = dict(plan["runs"], **{"mcp-release": identity})
    with reader():
        verdict = c.verify(policy, "publish-mcp", request, pins, c.GitHub(), engine_request=original)
    require(verdict["passed"], str(verdict["errors"]))
    release = existing_release(version, engine, sha)
    require(release and not publication_assets(plan, release, allow_record=True),
            "public bytes differ from the qualified bundle")
    verify_public_module(version, sha)
    record = {"schema_version": 1, "manifest_sha256": plan["assets"]["release-manifest.json"],
              "assets": plan["assets"], "runs": pins, "publisher": identity["run_id"], "attempt": identity["run_attempt"]}
    with_hold(sha, plan["base"])
    if not any(f["name"] == "publication.json" for f in release["assets"]):
        file = folder / "publication.json"
        c.write(record, file)
        command("gh", "release", "upload", version, str(file), "-R", REPO)
    release = existing_release(version, engine, sha)
    publication_status(release, json.loads(asset(REPO, release, "publication.json")), expected=record)
    report_result(release)
    output(completed=engine)


if __name__ == "__main__":
    operations = {"prepare": prepare, "authorize": authorize, "promote": promote,
                  "stage": stage, "publish": publish, "finalize": finalize}
    operations[sys.argv[1]](Path(os.environ["RUNNER_TEMP"]))
