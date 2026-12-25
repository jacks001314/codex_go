import sys
sys.path.insert(0, 'update/_work')
from patchlib import replace_once

replace_once(
    'turn/skills_tools.go',
    '''func skillToolCursor(value any, offset int) string {
	encoded, _ := json.Marshal(value)
	fingerprint := sha256.Sum256(encoded)
	return fmt.Sprintf("%x:%d", fingerprint[:8], offset)
}
''',
    '''func skillToolFingerprint(value any) string {
	encoded, _ := json.Marshal(value)
	fingerprint := sha256.Sum256(encoded)
	return fmt.Sprintf("%x", fingerprint[:8])
}

func skillToolCursor(value any, offset int) string {
	return fmt.Sprintf("%s:%d", skillToolFingerprint(value), offset)
}
''',
)

replace_once(
    'turn/skills_tools.go',
    '''	complete := skillsReadResponse{Resource: resource, Contents: contents[start:], SkillRoot: cloneStringPtr(skillRoot)}
	if skillToolSerializedLen(complete) <= maxResponseBytes {
		return complete, nil
	}
	lower := start
	upper := len(contents)
	var best *skillsReadResponse
	for lower < upper {
		end := lower + (upper-lower+1)/2
		for end > lower && !isUTF8Boundary(contents, end) {
			end--
		}
		if end == lower {
			break
		}
		cursor := skillToolCursor(contents, end)
''',
    '''	complete := skillsReadResponse{Resource: resource, Contents: contents[start:], SkillRoot: cloneStringPtr(skillRoot)}
	if skillToolSerializedLen(complete) <= maxResponseBytes {
		return complete, nil
	}
	// Rust #70550: only the cursor offset changes between candidate pages, so
	// fingerprint the resource once instead of for every binary-search step.
	fingerprint := skillToolFingerprint(contents)
	lower := start
	upper := len(contents)
	var best *skillsReadResponse
	for lower < upper {
		end := lower + (upper-lower+1)/2
		for end > lower && !isUTF8Boundary(contents, end) {
			end--
		}
		if end == lower {
			break
		}
		cursor := fmt.Sprintf("%s:%d", fingerprint, end)
''',
)
print("patched")
