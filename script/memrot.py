"""Read-only: how many code references in agent memory and CLAUDE.md files have gone stale.

    python3 script/memrot.py <projects-root>

<projects-root> is the directory holding your git checkouts and winze stores.

Doc sets:
  memory  ~/.claude/projects/<enc>/memory/*.md, root decoded from <enc>
  claude  CLAUDE.md files under <projects-root> (depth 3), root = their git toplevel
  store   winze memory stores <projects-root>/*-memory/*.go (Brief/Quote text)
A backticked token (or, in stores, a path token inside a string) is a PATH ref if it looks like a
file path, a SYMBOL ref if it looks like a Go identifier. Each resolves against its root:
  ok       exists now
  stale    gone now, but present somewhere in the root's git history (paths) or in one of
           6 history snapshots (symbols)
  unknown  never seen (other repo, typo, planned, generic word)
Prints JSON totals per set and a random sample of stale refs with their line, for hand review.
"""
import json, os, random, re, subprocess, sys, time
from collections import defaultdict
HOME = os.path.expanduser("~")
if len(sys.argv) != 2:
    sys.exit("usage: memrot.py <projects-root>")
DOCS = os.path.abspath(os.path.expanduser(sys.argv[1]))

def sh(cwd, *a):
    try:
        return subprocess.run(a, cwd=cwd, capture_output=True, text=True, errors="replace", timeout=120).stdout
    except Exception:
        return ""

def decode(enc):
    parts = enc.strip("-").split("-")
    def walk(i, cur):
        if i == len(parts):
            return cur if os.path.isdir(cur) else None
        for j in range(len(parts), i, -1):
            for sep in ("-", ".", "_"):
                seg = sep.join(parts[i:j])
                nxt = os.path.join(cur, seg)
                if os.path.isdir(nxt):
                    r = walk(j, nxt)
                    if r: return r
        return None
    return walk(0, "/")

TICK = re.compile(r"`([^`\n]{2,160})`")
PATH = re.compile(r"^(?:~/|/|\./)?[\w.@\-]+(?:/[\w.@\-]+)+/?$|^[\w\-]+\.(?:go|py|sh|md|json|ya?ml|toml|ts|tsx|js|sql)$")
INSTR = re.compile(r"(?<![\w/])((?:[\w.\-]+/)+[\w\-]+\.(?:go|py|sh|md|json|ya?ml|toml|ts|tsx|js|sql))\b")
GOID = re.compile(r"^(?:\w+\.)?([A-Za-z_]\w{2,})(?:\(\))?$")
DECL = re.compile(r"^\s*(?:func\s+(?:\([^)]*\)\s*)?([A-Za-z_]\w*)|type\s+([A-Za-z_]\w*)|(?:var|const)\s+([A-Za-z_]\w*))", re.M)

class Root:
    cache = {}
    @classmethod
    def get(cls, d):
        if d not in cls.cache: cls.cache[d] = cls(d)
        return cls.cache[d]
    def __init__(self, d):
        self.dir = d
        top = sh(d, "git", "rev-parse", "--show-toplevel").strip() if d else ""
        self.git = top or None
        self.ever = set(); self.now_names = None; self.ever_names = None; self.is_go = False
        if self.git:
            self.ever = set(sh(self.git, "git", "log", "--all", "--name-only", "--format=").split())
            self.is_go = os.path.exists(os.path.join(self.git, "go.mod"))
    def path_now(self, tok):
        t = tok.rstrip("/")
        if t.startswith("~/"): return os.path.exists(os.path.join(HOME, t[2:]))
        if t.startswith("/"): return os.path.exists(t)
        t = t[2:] if t.startswith("./") else t
        if self.dir and os.path.exists(os.path.join(self.dir, t)): return True
        if self.git and os.path.exists(os.path.join(self.git, t)): return True
        if "/" not in t and self.git:  # bare filename: anywhere in tree
            return bool(sh(self.git, "git", "ls-files", f"*{t}").strip())
        return False
    def path_ever(self, tok):
        t = tok.rstrip("/")
        if t.startswith("~/"): t = os.path.join(HOME, t[2:])
        if t.startswith("/"):
            if not self.git or not t.startswith(self.git + "/"): return None
            t = t[len(self.git) + 1:]
        t = t[2:] if t.startswith("./") else t
        return any(p == t or p.startswith(t + "/") or p.endswith("/" + t) for p in self.ever)
    def names(self):
        if self.now_names is None:
            self.now_names, self.ever_names = set(), set()
            if self.git and self.is_go:
                commits = sh(self.git, "git", "rev-list", "--first-parent", "HEAD").split()
                picks = [commits[round(i * (len(commits) - 1) / 5)] for i in range(6)] if commits else []
                for k, c in enumerate(picks):
                    files = [f for f in sh(self.git, "git", "ls-tree", "-r", "--name-only", c).split() if f.endswith(".go")]
                    got = set()
                    for i in range(0, len(files), 300):
                        blob = sh(self.git, "git", "show", *[f"{c}:{f}" for f in files[i:i+300]])
                        got |= {next(g for g in m.groups() if g) for m in DECL.finditer(blob)}
                    if k == 0: self.now_names = got  # newest first
                    self.ever_names |= got
        return self.now_names, self.ever_names

def classify(root, kind, tok, key):
    if kind == "path":
        if root.path_now(tok): return "ok"
        e = root.path_ever(tok)
        return "stale" if e else ("abs_missing" if e is None and tok.startswith(("/", "~")) else "unknown")
    now, ever = root.names()
    if not root.is_go: return None
    if key in now: return "ok"
    return "stale" if key in ever else "unknown"

def refs_in(text, store=False):
    out = []
    for line in text.splitlines():
        toks = TICK.findall(line)
        if store: toks += INSTR.findall(line)
        for t in toks:
            t = t.strip()
            if PATH.match(t) and not t.startswith("http"):
                out.append(("path", t, t, line.strip()[:200]))
            elif not store:
                m = GOID.match(t)
                if m and (m.group(1)[0].isupper() or "(" in t or re.search(r"[a-z][A-Z]", m.group(1))):
                    out.append(("symbol", t, m.group(1), line.strip()[:200]))
    return out

docs = []  # (set, file, root_dir, store?)
pdir = os.path.join(HOME, ".claude", "projects")
for enc in sorted(os.listdir(pdir)):
    md = os.path.join(pdir, enc, "memory")
    if os.path.isdir(md):
        root = decode(enc)
        for f in sorted(os.listdir(md)):
            if f.endswith(".md") and f != "MEMORY.md":
                docs.append(("memory", os.path.join(md, f), root, False))
for f in sh(DOCS, "find", ".", "-maxdepth", "3", "-name", "CLAUDE.md", "-not", "-path", "*/node_modules/*").split():
    p = os.path.normpath(os.path.join(DOCS, f)); docs.append(("claude", p, os.path.dirname(p), False))
for st in sorted(os.listdir(DOCS)):
    if st.endswith("-memory") and os.path.isdir(os.path.join(DOCS, st)):
        for f in sorted(os.listdir(os.path.join(DOCS, st))):
            if f.endswith(".go"):
                docs.append(("store:" + st, os.path.join(DOCS, st, f), None, True))

store_roots = [os.path.join(DOCS, d) for d in os.listdir(DOCS) if os.path.isdir(os.path.join(DOCS, d, ".git"))]
tot = defaultdict(lambda: defaultdict(int)); stale = []; age = defaultdict(lambda: defaultdict(int))
noroot = defaultdict(int); now = time.time()
for setname, f, rootdir, store in docs:
    try: text = open(f, errors="replace").read()
    except Exception: continue
    if not store and rootdir is None: noroot[setname] += 1; continue
    ageb = "<30d" if now - os.path.getmtime(f) < 30*86400 else ("30-90d" if now - os.path.getmtime(f) < 90*86400 else ">90d")
    for kind, tok, key, line in refs_in(text, store):
        if store:
            r = None
            for sr in store_roots:  # lenient: ok if it exists in any repo; stale if ever in any
                c = classify(Root.get(sr), kind, tok, key)
                if c == "ok": r = "ok"; break
                if c == "stale": r = "stale"
            r = r or "unknown"
        else:
            r = classify(Root.get(rootdir), kind, tok, key)
        if r is None: continue
        tot[setname.split(":")[0] if not store else setname][f"{kind}_{r}"] += 1
        age[setname if not store else "store"][f"{ageb}_{r}"] += 1
        if r == "stale": stale.append({"set": setname, "file": f.replace(HOME, "~"), "ref": tok, "line": line})

random.seed(7)
print(json.dumps({"docs": len(docs), "noroot": noroot, "totals": tot, "by_age": age,
                  "stale_n": len(stale), "sample": random.sample(stale, min(40, len(stale)))}, indent=1))
