#!/usr/bin/env bash
# check-docs.sh — documentation integrity guards for μVNC Relay.
#
# Checks:
#   1. Every relative Markdown link resolves to an existing file.
#   2. Fenced YAML examples documented in README.md / docs/INSTALL.md with a
#      top-level targets: or features: key pass `microvnc-relay --check-config`.
#   3. No stale Go 1.26.10 references; the required version comes from go.mod.
#   4. Images referenced from README.md / docs/INSTALL.md exist and are < 256 KB.
#   5. Release asset names in .github/workflows/release.yml appear verbatim in
#      docs/INSTALL.md.
#   6. Every backticked Go source anchor (`path/file.go:LINE` or
#      `path/file.go:START-END`) in docs/API.md and docs/CONFIGURATION.md points
#      at an existing file and a line (or range) within that file.
#
# Exits non-zero if any check fails.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT"

FAILURES=0
pass() { echo "PASS: $*"; }
fail() { echo "FAIL: $*"; FAILURES=$((FAILURES + 1)); }

# ---------------------------------------------------------------------------
# CHECK 1 — Markdown link resolution
# ---------------------------------------------------------------------------
check1_output=""
if check1_output="$(python3 - <<'PY'
import os
import re
import subprocess

try:
    files = subprocess.check_output(
        ["git", "ls-files", "*.md"], text=True
    ).splitlines()
except Exception:
    files = []
    for root, dirs, names in os.walk("."):
        dirs[:] = [d for d in dirs if d not in (".git", "node_modules")]
        for name in names:
            if name.endswith(".md"):
                files.append(os.path.relpath(os.path.join(root, name), "."))

LINK_RE = re.compile(r"!?\[[^\]]*\]\(([^)]+)\)")
bad = []
total = 0
for f in sorted(files):
    if not os.path.isfile(f):
        continue
    text = open(f, encoding="utf-8").read()
    for m in LINK_RE.finditer(text):
        raw = m.group(1).strip()
        target = raw.split()[0].strip("<>") if raw.split() else ""
        if not target or target.startswith("#"):
            continue
        if re.match(r"^[A-Za-z][A-Za-z0-9+.-]*:", target):
            # http:, https:, mailto:, etc.
            continue
        path = target.split("#", 1)[0]
        if not path:
            continue
        resolved = os.path.normpath(os.path.join(os.path.dirname(f), path))
        total += 1
        if not os.path.exists(resolved):
            bad.append(f"  {f}: {raw} -> {resolved} (missing)")

if bad:
    print(f"{len(bad)} of {total} relative links failed in {len(files)} Markdown files")
    print("\n".join(bad))
    raise SystemExit(1)
print(f"{total} relative links resolve across {len(files)} Markdown files")
PY
)"; then
    pass "1 Markdown links: $check1_output"
else
    fail "1 Markdown links"
    echo "$check1_output"
fi

# ---------------------------------------------------------------------------
# CHECK 2 — documented YAML examples pass --check-config
# ---------------------------------------------------------------------------
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

if ! CGO_ENABLED=0 go build -o "$TMP/microvnc-relay" ./cmd/microvnc-relay >/dev/null 2>&1; then
    fail "2 documented YAML examples: failed to build ./cmd/microvnc-relay"
else
    mkdir -p "$TMP/blocks"
    : > "$TMP/manifest"
    python3 - "$TMP" <<'PY'
import os
import re
import sys

tmp = sys.argv[1]
n = 0
for doc in ("README.md", "docs/INSTALL.md"):
    text = open(doc, encoding="utf-8").read()
    for m in re.finditer(r"```yaml\n(.*?)```", text, re.S):
        content = m.group(1)
        root = None
        for candidate in ("targets", "features"):
            if re.search(r"^" + candidate + r"\s*:", content, re.M):
                root = candidate
                break
        if root is None:
            continue
        n += 1
        d = os.path.join(tmp, "blocks", str(n))
        os.makedirs(d)
        if root == "targets":
            # A top-level `targets:` block is a targets.yaml payload, not a
            # config.Config document; pair it with config.example.yaml so the
            # loader validates the targets file via server.targets_file.
            with open(os.path.join(d, "targets.yaml"), "w", encoding="utf-8") as fh:
                fh.write(content)
            with open(os.path.join(d, "config.yaml"), "w", encoding="utf-8") as fh:
                fh.write(open("config.example.yaml", encoding="utf-8").read())
        else:
            with open(os.path.join(d, "config.yaml"), "w", encoding="utf-8") as fh:
                fh.write(content)
        with open(os.path.join(tmp, "manifest"), "a", encoding="utf-8") as fh:
            fh.write(f"{d}|{root}|{doc}\n")
PY

    check2_total=0
    check2_failed=0
    while IFS='|' read -r dir root source; do
        [[ -z "$dir" ]] && continue
        check2_total=$((check2_total + 1))
        if ! (cd "$dir" && "$TMP/microvnc-relay" -c config.yaml --check-config) >"$dir/out.log" 2>&1; then
            check2_failed=$((check2_failed + 1))
            echo "  $source: $root block failed --check-config:"
            sed 's/^/    /' "$dir/out.log"
        fi
    done < "$TMP/manifest"

    if [[ "$check2_failed" -eq 0 ]]; then
        pass "2 documented YAML examples: $check2_total blocks checked, all valid"
    else
        fail "2 documented YAML examples: $check2_failed of $check2_total blocks failed"
    fi
fi

# ---------------------------------------------------------------------------
# CHECK 3 — version drift (must match go.mod)
# ---------------------------------------------------------------------------
required_go="$(awk '$1 == "go" {print $2; exit}' go.mod)"
stale_go="$(grep -rn "1\.26\.10" README.md docs/ web/README.md 2>/dev/null || true)"
if [[ -z "$stale_go" ]]; then
    pass "3 version drift: no 1.26.10 references (go.mod requires $required_go)"
else
    fail "3 version drift: stale 1.26.10 references found"
    while IFS= read -r line; do
        echo "  $line"
    done <<< "$stale_go"
fi

# ---------------------------------------------------------------------------
# CHECK 4 — image integrity
# ---------------------------------------------------------------------------
check4_output=""
if check4_output="$(python3 - <<'PY'
import os
import re

IMG_RE = re.compile(r"!\[[^\]]*\]\(([^)\s]+)(?:\s+\"[^\"]*\")?\)")
MAX_BYTES = 256 * 1024
bad = []
count = 0
for doc in ("README.md", "docs/INSTALL.md"):
    text = open(doc, encoding="utf-8").read()
    for m in IMG_RE.finditer(text):
        path = m.group(1)
        if re.match(r"^[A-Za-z][A-Za-z0-9+.-]*:", path):
            continue
        count += 1
        if not os.path.isfile(path):
            bad.append(f"  {doc}: {path} (missing)")
        elif os.path.getsize(path) >= MAX_BYTES:
            bad.append(
                f"  {doc}: {path} ({os.path.getsize(path)} bytes >= 256 KB)"
            )
if bad:
    print(f"{len(bad)} of {count} referenced image(s) failed")
    print("\n".join(bad))
    raise SystemExit(1)
print(f"{count} referenced image(s) exist and are < 256 KB")
PY
)"; then
    pass "4 image integrity: $check4_output"
else
    fail "4 image integrity"
    echo "$check4_output"
fi

# ---------------------------------------------------------------------------
# CHECK 5 — release asset names documented in docs/INSTALL.md
# ---------------------------------------------------------------------------
asset_total=0
asset_failed=0
while IFS= read -r asset; do
    [[ -z "$asset" ]] && continue
    asset_total=$((asset_total + 1))
    if ! grep -Fq -- "$asset" docs/INSTALL.md; then
        asset_failed=$((asset_failed + 1))
        echo "  release asset not documented in docs/INSTALL.md: $asset"
    fi
done < <(sed -nE 's/^[[:space:]]*asset:[[:space:]]*([^[:space:]]+)[[:space:]]*$/\1/p' .github/workflows/release.yml)

if [[ "$asset_failed" -eq 0 ]]; then
    pass "5 release assets: all $asset_total asset names appear in docs/INSTALL.md"
else
    fail "5 release assets: $asset_failed of $asset_total asset names missing from docs/INSTALL.md"
fi

# ---------------------------------------------------------------------------
# CHECK 6 — Go source anchor validity (file exists, lines in range)
# ---------------------------------------------------------------------------
check6_output=""
if check6_output="$(python3 - <<'PY'
import os
import re

DOCS = ("docs/API.md", "docs/CONFIGURATION.md")
ANCHOR_RE = re.compile(r"`([^`\s]+\.go):(\d+)(?:-(\d+))?`")
bad = []
total = 0
per_doc = {}
for doc in DOCS:
    if not os.path.isfile(doc):
        bad.append(f"  {doc}: documentation file missing")
        per_doc[doc] = 0
        continue
    text = open(doc, encoding="utf-8").read()
    n = 0
    for m in ANCHOR_RE.finditer(text):
        n += 1
        total += 1
        rel = m.group(1)
        start = int(m.group(2))
        end = int(m.group(3)) if m.group(3) else None
        anchor = m.group(0).strip("`")
        if not os.path.isfile(rel):
            bad.append(f"  {doc}: `{anchor}` -> missing file {rel}")
            continue
        with open(rel, encoding="utf-8", errors="replace") as fh:
            lines = sum(1 for _ in fh)
        if start < 1 or start > lines:
            bad.append(
                f"  {doc}: `{anchor}` -> start line {start} out of range "
                f"({rel} has {lines} lines)"
            )
        elif end is not None and (end < start or end > lines):
            bad.append(
                f"  {doc}: `{anchor}` -> line range {start}-{end} out of range "
                f"({rel} has {lines} lines)"
            )
    per_doc[doc] = n

if bad:
    print(f"{len(bad)} of {total} Go anchors failed "
          f"(API.md: {per_doc.get('docs/API.md', 0)}, "
          f"CONFIGURATION.md: {per_doc.get('docs/CONFIGURATION.md', 0)})")
    print("\n".join(bad))
    raise SystemExit(1)
print(f"{total} Go anchors valid "
      f"(API.md: {per_doc.get('docs/API.md', 0)}, "
      f"CONFIGURATION.md: {per_doc.get('docs/CONFIGURATION.md', 0)})")
PY
)"; then
    pass "6 Go source anchors: $check6_output"
else
    fail "6 Go source anchors"
    echo "$check6_output"
fi

# ---------------------------------------------------------------------------
# Summary
# ---------------------------------------------------------------------------
echo
if [[ "$FAILURES" -eq 0 ]]; then
    echo "SUMMARY: all 6 documentation checks passed"
    exit 0
else
    echo "SUMMARY: $FAILURES of 6 documentation checks failed"
    exit 1
fi
