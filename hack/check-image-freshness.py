#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Compare third-party image tags with public registry listings."""
import concurrent.futures
import json
import re
import subprocess
import urllib.parse
import urllib.request
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
REFERENCE = re.compile(r"([\w./-]+)(?::([\w.-]+))?@(sha256:[a-f0-9]{64})")
VERSION = re.compile(r"(v?)(\d+(?:\.\d+)*)(.*)")


def pins():
    # The lock also pins images used by tag without an inline digest.
    lock = (ROOT / "deploy/kubernetes/dependencies/versions.lock.yaml").read_text()
    images = lock.split("\nimages:\n", 1)[1]
    found = set(re.findall(r'^    repository: (\S+)\n    (?:tag|version): "?([\w.-]+)"?$', images, re.M))
    digests = {}
    files = subprocess.check_output(["git", "ls-files", "hack", "examples", "internal/operator", ".github/workflows",
                                     "deploy/kubernetes/backup"], cwd=ROOT, text=True)
    for path in files.splitlines():
        if path.endswith("_test.go"):
            continue
        for repo, tag, digest in REFERENCE.findall((ROOT / path).read_bytes().decode(errors="replace")):
            repo = repo.lstrip("-").removeprefix("docker.io/")
            if repo == "postgres":
                repo = "library/postgres"
            key = (repo, tag)
            found.add(key)
            digests.setdefault(key, set()).add(digest)
    keys = {(repo.removeprefix("docker.io/"), tag) for repo, tag in found}
    return [(repo, tag, digests.get((repo, tag), set())) for repo, tag in sorted(keys)]


def read_json(url, token=None):
    headers = {"User-Agent": "kubeneuron-image-freshness"}
    if token:
        headers["Authorization"] = "Bearer " + token
    with urllib.request.urlopen(urllib.request.Request(url, headers=headers), timeout=12) as response:
        return json.load(response)


def tags(repo, prefix):
    registry, _, name = repo.partition("/")
    if registry in ("registry.k8s.io", "nvcr.io", "public.ecr.aws"):
        token = None
        if registry != "registry.k8s.io":
            params = {"service": "registry" if registry == "nvcr.io" else registry,
                      "scope": f"repository:{name}:pull"}
            endpoint = "https://nvcr.io/token" if registry == "nvcr.io" else "https://public.ecr.aws/token/"
            token = read_json(endpoint + "?" + urllib.parse.urlencode(params))["token"]
        return read_json(f"https://{registry}/v2/{name}/tags/list", token)["tags"]
    name = repo if "/" in repo else "library/" + repo
    query = urllib.parse.urlencode({"page_size": 100, "name": prefix})
    url = f"https://hub.docker.com/v2/repositories/{name}/tags?{query}"
    result = []
    while url:
        page = read_json(url)
        result.extend(entry["name"] for entry in page["results"])
        url = page["next"]
    return result


# Publisher-authored notes for versioned releases. Look up each intervening
# image tag: checking just the latest release misses earlier security fixes.
RELEASES = {
    "nvcr.io/nvidia/cloud-native/k8s-mig-manager": "NVIDIA/mig-parted",
    "registry.k8s.io/kueue/kueue": "kubernetes-sigs/kueue",
    "prom/alertmanager": "prometheus/alertmanager",
    "grafana/grafana": "grafana/grafana",
    "prom/prometheus": "prometheus/prometheus",
    "victoriametrics/operator": "VictoriaMetrics/operator",
    "registry.k8s.io/nfd/node-feature-discovery": "kubernetes-sigs/node-feature-discovery",
    "nvcr.io/nvidia/gpu-operator": "NVIDIA/gpu-operator",
    "nvcr.io/nvidia/k8s-device-plugin": "NVIDIA/k8s-device-plugin",
    "nvcr.io/nvidia/k8s/container-toolkit": "NVIDIA/nvidia-container-toolkit",
}
SECURITY = re.compile(r"\b(?:security|vulnerabilit(?:y|ies)|CVE-\d{4}-\d+)\b", re.I)


def release_notes(repo, newer):
    if not newer:
        return "no intervening release"
    project = RELEASES.get(repo)
    if not project:
        return "security status unknown: review publisher notes"
    results = []
    for _, tag in sorted(newer):
        upstream = tag if tag.startswith("v") else "v" + tag
        url = f"https://github.com/{project}/releases/tag/{upstream}"
        try:
            release = read_json(f"https://api.github.com/repos/{project}/releases/tags/{upstream}")
            body = release.get("body") or ""
            if not body:
                status = "no release text"
            elif SECURITY.search(body):
                status = "mentions security, a vulnerability or a CVE"
            else:
                status = "no explicit security mention"
        except (OSError, ValueError):
            status = "notes unavailable"
        results.append(f"{status}: {url}")
    return " | ".join(results)


def compare(pin):
    repo, tag, pinned = pin
    if not tag:
        return f"{repo}@{', '.join(sorted(pinned))}  unknown (digest only; no release line specified)"
    match = VERSION.fullmatch(tag)
    if not match:
        return f"{repo}:{tag}  unknown (unsupported version format)"
    leading, digits, variant = match.groups()
    numbers = digits.split(".")
    line_parts = numbers[:1] if repo == "nvcr.io/nvidia/driver" else numbers[:2]
    line = ".".join(line_parts)
    # The driver tag includes its target OS. Compare the Ubuntu variant named
    # in the lock, and preserve the packaging variant of all other pins.
    suffix = "-ubuntu22.04" if repo == "nvcr.io/nvidia/driver" else variant
    pattern = re.compile(re.escape(leading + line) + r"((?:\.\d+)*)" + re.escape(suffix))
    current = tuple(map(int, numbers[len(line_parts):]))
    if repo == "nvcr.io/nvidia/k8s/dcgm-exporter":
        # DCGM and the exporter have independent major.minor.patch versions.
        exporter = re.fullmatch(r"-(\d+\.\d+)\.(\d+)(-.+)", variant)
        if not exporter or len(numbers) != 3:
            return f"{repo}:{tag}  unknown (unsupported DCGM exporter tag)"
        series, exporter_patch, packaging = exporter.groups()
        pattern = re.compile(re.escape(leading + line) + r"\.(\d+)-" +
                             re.escape(series) + r"\.(\d+)" + re.escape(packaging))
        current = (int(numbers[2]), int(exporter_patch))
    try:
        available = []
        for candidate in tags(repo, leading + line):
            if m := pattern.fullmatch(candidate):
                patch = tuple(map(int, m.group(1).strip(".").split("."))) if m.group(1) else ()
                if m.lastindex == 2:
                    patch += (int(m.group(2)),)
                available.append((patch, candidate))
        latest = max(available)[1] if available else "unknown (no matching tag)"
        if not available:
            notes = "security status unknown"
        elif len(numbers) < 3:
            name = repo if "/" in repo else "library/" + repo
            remote = read_json(f"https://hub.docker.com/v2/repositories/{name}/tags/{tag}").get("digest")
            if not remote or not pinned:
                notes = "floating tag; digest unavailable"
            elif pinned == {remote}:
                notes = "floating tag; pinned digest matches registry"
            else:
                notes = f"floating tag; registry digest {remote}, pinned {', '.join(sorted(pinned))}; review publisher notes"
        else:
            notes = release_notes(repo, [entry for entry in available if entry[0] > current])
        return f"{repo}:{tag}  ->  {latest}  [{notes}]"
    except (OSError, ValueError, KeyError) as error:
        return f"{repo}:{tag}  unknown (registry lookup failed: {error})"


if __name__ == "__main__":
    with concurrent.futures.ThreadPoolExecutor(max_workers=5) as pool:
        for row in pool.map(compare, pins()):
            print(row, flush=True)
