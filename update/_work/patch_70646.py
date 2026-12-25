import sys
sys.path.insert(0, 'update/_work')
from patchlib import replace_once

replace_once(
    'rollout/rollout.go',
    "\tdir := filepath.Dir(path)\n\tif err := os.MkdirAll(dir, 0o755); err != nil {\n\t\treturn nil, err\n\t}\n\tfile, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)\n",
    "\tdir := filepath.Dir(path)\n\t// Rust #70646: new rollout directories and logs are owner-only without\n\t// touching the modes of directories or files that already exist.\n\tif err := os.MkdirAll(dir, 0o700); err != nil {\n\t\treturn nil, err\n\t}\n\tfile, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)\n",
)
print("patched")
