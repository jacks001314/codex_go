import sys
sys.path.insert(0, 'update/_work')
from patchlib import replace_once

# 1. imports: add errors
replace_once(
    'sandbox/mxc/prepare_windows.go',
    '\t"fmt"\n\t"os"\n',
    '\t"errors"\n\t"fmt"\n\t"os"\n',
)

# 2. PrepareFileSystemPolicy: prune + error-returning expansion
replace_once(
    'sandbox/mxc/prepare_windows.go',
    '\tlogLaunch("phase=expand_volume_grants")\n'
    '\texpandedWrite := expandVolumeRootPaths(write.values(), volumes)\n',
    '\tlogLaunch("phase=expand_volume_grants")\n'
    '\tpruneUnavailableVolumeRoots(&write, volumes)\n'
    '\tpruneUnavailableVolumeRoots(&read, volumes)\n'
    '\texpandedWrite, err := expandVolumeRootPaths(write.values(), volumes)\n'
    '\tif err != nil {\n'
    '\t\treturn nil, err\n'
    '\t}\n',
)

# 3. PrepareEntriesPolicy: prune + error-returning expansion
replace_once(
    'sandbox/mxc/prepare_windows.go',
    '\texpandedWrite := expandVolumeRootPaths(write.values(), volumes)\n'
    '\tfor path := range deny.paths {\n'
    '\t\tdelete(expandedWrite, path)\n'
    '\t}\n'
    '\texpandedRead := expandReadVolumeRoots(read.values())\n'
    '\tfor path := range expandedWrite {\n'
    '\t\tdelete(expandedRead, path)\n'
    '\t}\n'
    '\tfor path := range deny.paths {\n'
    '\t\tdelete(expandedRead, path)\n'
    '\t}\n'
    '\treturn &FileSystemPolicy{\n',
    '\tpruneUnavailableVolumeRoots(&write, volumes)\n'
    '\tpruneUnavailableVolumeRoots(&read, volumes)\n'
    '\texpandedWrite, err := expandVolumeRootPaths(write.values(), volumes)\n'
    '\tif err != nil {\n'
    '\t\treturn nil, err\n'
    '\t}\n'
    '\tfor path := range deny.paths {\n'
    '\t\tdelete(expandedWrite, path)\n'
    '\t}\n'
    '\texpandedRead := expandReadVolumeRoots(read.values())\n'
    '\tfor path := range expandedWrite {\n'
    '\t\tdelete(expandedRead, path)\n'
    '\t}\n'
    '\tfor path := range deny.paths {\n'
    '\t\tdelete(expandedRead, path)\n'
    '\t}\n'
    '\treturn &FileSystemPolicy{\n',
)
print("patched prepare call sites")
