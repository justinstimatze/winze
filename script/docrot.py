"""Doc-to-code reference rot, measured from git history. No API calls.

For each of N evenly spaced snapshots of a repo:
  - pull backticked references out of every tracked .md file
  - classify each as a PATH (looks like a repo file/dir) or a SYMBOL (Go identifier)
  - resolve it against that snapshot's tree (paths) or declared Go names (symbols)
A reference is STALE at a snapshot if it does not resolve there but did resolve
at some earlier snapshot (so "never existed / not code" noise is excluded).

Output: per-snapshot counts, plus a sample of stale refs at HEAD for hand review.
"""
import json, re, subprocess, sys
from collections import defaultdict

repo, n = sys.argv[1], int(sys.argv[2]) if len(sys.argv) > 2 else 12

def git(*a):
    return subprocess.run(["git", "-C", repo, *a], capture_output=True, text=True, errors="replace").stdout

commits = git("rev-list", "--reverse", "--first-parent", "HEAD").split()
idx = sorted({round(i * (len(commits) - 1) / (n - 1)) for i in range(n)})
snaps = [commits[i] for i in idx]

TICK = re.compile(r"`([^`\n]{2,120})`")
PATHLIKE = re.compile(r"^(?:\./)?[\w.\-]+(?:/[\w.\-]+)+/?$|^[\w\-]+\.(?:go|py|sh|md|json|ya?ml|toml|ts|js)$")
GOIDENT = re.compile(r"^(?:\w+\.)?([A-Za-z_]\w{2,})(?:\(\))?$")
DECL = re.compile(r"^\s*(?:func\s+(?:\([^)]*\)\s*)?([A-Za-z_]\w*)|type\s+([A-Za-z_]\w*)|(?:var|const)\s+([A-Za-z_]\w*))", re.M)
GROUPED = re.compile(r"^\s+([A-Za-z_]\w*)\s*(?:=|\s[\w\[\]\*\.]+\s*=|\s[\w\[\]\*\.]+$)", re.M)

def snapshot(c):
    files = git("ls-tree", "-r", "--name-only", c).split("\n")
    paths = set(f for f in files if f)
    dirs = {p.rsplit("/", 1)[0] for p in paths if "/" in p}
    for d in list(dirs):
        while "/" in d:
            d = d.rsplit("/", 1)[0]; dirs.add(d)
    names = set()
    gofiles = [f for f in paths if f.endswith(".go")]
    for i in range(0, len(gofiles), 200):
        blob = git("show", *[f"{c}:{f}" for f in gofiles[i:i+200]])
        for m in DECL.finditer(blob):
            names.add(next(g for g in m.groups() if g))
        for m in GROUPED.finditer(blob):
            names.add(m.group(1))
    refs = []  # (mdfile, kind, token, key)
    for f in paths:
        if not f.endswith(".md"):
            continue
        for tok in TICK.findall(git("show", f"{c}:{f}")):
            t = tok.strip()
            if PATHLIKE.match(t) and not t.startswith(("http", "~", "/")):
                refs.append((f, "path", t, t.lstrip("./").rstrip("/")))
            else:
                m = GOIDENT.match(t)
                if m and (m.group(1)[0].isupper() or "(" in t or "." in t or re.search(r"[a-z][A-Z]", m.group(1))):
                    refs.append((f, "symbol", t, m.group(1)))
    return paths | dirs, names, refs

def resolves(kind, key, paths, names):
    if kind == "path":
        return key in paths or any(p.endswith("/" + key) for p in paths)
    return key in names

ever_path, ever_sym = set(), set()
rows, last_stale = [], []
for c in snaps:
    paths, names, refs = snapshot(c)
    ever_path |= paths; ever_sym |= names
    count = defaultdict(int); stale = []
    for f, kind, tok, key in refs:
        ok = resolves(kind, key, paths, names)
        once = resolves(kind, key, ever_path, ever_sym)
        count[(kind, "ok" if ok else ("stale" if once else "unknown"))] += 1
        if not ok and once:
            stale.append({"file": f, "kind": kind, "ref": tok})
    date = git("show", "-s", "--format=%ad", "--date=short", c).strip()
    rows.append({"commit": c[:8], "date": date, **{f"{k}_{s}": v for (k, s), v in sorted(count.items())}})
    last_stale = stale

print(json.dumps({"repo": repo, "snapshots": rows, "stale_at_head": last_stale}, indent=1))
