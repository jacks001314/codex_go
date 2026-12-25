import subprocess, pathlib, tempfile, os
files = [
    "appserver/skills.go",
    "appserver/host_skill_provider.go",
    "appserver/runtime_router.go",
    "appserver/turn_runtime.go",
    "appserver/skill_discovery_bounds_like_rust_test.go",
]
for f in files:
    data = pathlib.Path(f).read_bytes().replace(b"\r\n", b"\n")
    tmp = pathlib.Path(tempfile.gettempdir()) / (pathlib.Path(f).name + ".lfcheck.go")
    tmp.write_bytes(data)
    result = subprocess.run(["gofmt", "-l", str(tmp)], capture_output=True, text=True)
    print(f, "OK" if not result.stdout.strip() else "NEEDS GOFMT")
