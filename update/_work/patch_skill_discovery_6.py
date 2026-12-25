import sys
sys.path.insert(0, "update/_work")
from patchlib import replace_once

replace_once("appserver/skills.go", "\t\tentry.Root = canonicalSkillRoot\n", "\t\tentry.Root = canonicalRoot\n")
print("ok")
