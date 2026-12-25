import sys, pathlib

def replace_once(path, old, new, count=1):
    p = pathlib.Path(path)
    text = p.read_text(encoding="utf-8")
    found = text.count(old)
    if found != count:
        raise SystemExit(f"{path}: expected {count} occurrence(s), found {found} for: {old[:80]!r}")
    p.write_text(text.replace(old, new, count), encoding="utf-8")
    print(f"patched {path}")
