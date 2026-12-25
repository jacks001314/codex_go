import sys
sys.path.insert(0, "update/_work")
from patchlib import replace_once

replace_once(
    "appserver/skills.go",
    '\t"path/filepath"\n\t"sort"\n',
    '\t"path/filepath"\n\t"runtime"\n\t"sort"\n',
)
print("ok")
