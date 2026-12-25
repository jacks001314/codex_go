import sys
sys.path.insert(0, 'update/_work')
from patchlib import replace_once

replace_once(
    'sandbox/mxc/prepare_windows_like_rust_test.go',
    '\twrite := expandVolumeRootPaths([]string{volume}, []string{volume})\n',
    '\twrite, err := expandVolumeRootPaths([]string{volume}, []string{volume})\n'
    '\tif err != nil {\n'
    '\t\tt.Fatalf("expandVolumeRootPaths() error = %v", err)\n'
    '\t}\n',
)
replace_once(
    'sandbox/mxc/prepare_windows_test.go',
    '\texpanded := expandVolumeRootPaths([]string{root}, []string{root})\n',
    '\texpanded, err := expandVolumeRootPaths([]string{root}, []string{root})\n'
    '\tif err != nil {\n'
    '\t\tt.Fatalf("expandVolumeRootPaths() error = %v", err)\n'
    '\t}\n',
)
print("patched tests")
