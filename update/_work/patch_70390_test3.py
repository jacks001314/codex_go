import pathlib
p = pathlib.Path('sandbox/mxc/prepare_windows_like_rust_test.go')
text = p.read_text(encoding='utf-8').rstrip('\n')
text += '''

// Mirrors Rust #70390: an unavailable volume root (for example a locked
// BitLocker drive) is pruned and never fails policy preparation, while an
// available volume keeps its generated child grants.
func TestPruneUnavailableVolumeRootsLikeRust(t *testing.T) {
	available := t.TempDir()
	child := filepath.Join(available, "child")
	if err := os.Mkdir(child, 0o755); err != nil {
		t.Fatalf("mkdir child: %v", err)
	}
	missing := filepath.Join(t.TempDir(), "locked-drive")
	write := pathSet{}
	write.add(available)
	write.add(missing)
	write.add(child)
	pruneUnavailableVolumeRoots(&write, []string{available, missing})
	if !write.has(available) {
		t.Fatalf("available volume was pruned: %#v", write.paths)
	}
	if !write.has(child) {
		t.Fatalf("ordinary child was pruned: %#v", write.paths)
	}
	if write.has(missing) {
		t.Fatalf("unavailable volume root was kept: %#v", write.paths)
	}
}

// Mirrors Rust #44289/#70390: expansion drops inaccessible volume roots
// instead of failing the whole policy, and still expands available volumes.
func TestExpandVolumeRootPathsSkipsUnavailableVolumeLikeRust(t *testing.T) {
	available := t.TempDir()
	child := filepath.Join(available, "child")
	if err := os.Mkdir(child, 0o755); err != nil {
		t.Fatalf("mkdir child: %v", err)
	}
	missing := filepath.Join(t.TempDir(), "locked-drive")
	expanded, err := expandVolumeRootPaths(
		[]string{available, missing, child},
		[]string{available, missing},
	)
	if err != nil {
		t.Fatalf("expandVolumeRootPaths() error = %v", err)
	}
	if _, ok := expanded[canonicalKeyForTest(child)]; !ok {
		t.Fatalf("available volume children were not expanded: %#v", expanded)
	}
	if _, ok := expanded[canonicalKeyForTest(missing)]; ok {
		t.Fatalf("unavailable volume root kept a grant: %#v", expanded)
	}
}
'''
p.write_text(text + '\n', encoding='utf-8', newline='\n')
print('ok')
