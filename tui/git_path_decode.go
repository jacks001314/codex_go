package tui

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// DecodeGitPath decodes one path from `git ls-files` printed with
// core.quotePath=true. Rust git-utils/src/operations.rs decode_git_path runs
// gix-quote's ansi_c::undo: an unquoted path comes back untouched, a quoted one
// has its C-style escapes expanded, and the caller rejects the result unless the
// whole line was consumed and the bytes are UTF-8. A path that cannot be decoded
// is reported instead of being passed to Git verbatim (Rust #65094).
func DecodeGitPath(line string) (string, bool) {
	if !strings.HasPrefix(line, `"`) {
		return line, utf8.ValidString(line)
	}
	if len(line) < 2 {
		return "", false
	}
	decoded := make([]byte, 0, len(line))
	index := 1
	for {
		position := strings.IndexAny(line[index:], `"\`)
		if position < 0 {
			return "", false
		}
		position += index
		decoded = append(decoded, line[index:position]...)
		if line[position] == '"' {
			index = position + 1
			break
		}
		if position+1 >= len(line) {
			return "", false
		}
		escape := line[position+1]
		next := position + 2
		switch escape {
		case 'n':
			decoded = append(decoded, '\n')
		case 'r':
			decoded = append(decoded, '\r')
		case 't':
			decoded = append(decoded, '\t')
		case 'a':
			decoded = append(decoded, 7)
		case 'b':
			decoded = append(decoded, 8)
		case 'v':
			decoded = append(decoded, 0x0b)
		case 'f':
			decoded = append(decoded, 0x0c)
		case '"', '\\':
			decoded = append(decoded, escape)
		case '0', '1', '2', '3':
			// Git always emits three octal digits, and a leading 0-3 keeps the
			// value inside one byte.
			if position+4 > len(line) {
				return "", false
			}
			value, err := strconv.ParseUint(line[position+1:position+4], 8, 8)
			if err != nil {
				return "", false
			}
			decoded = append(decoded, byte(value))
			next = position + 4
		default:
			return "", false
		}
		index = next
	}
	if index != len(line) || !utf8.Valid(decoded) {
		return "", false
	}
	return string(decoded), true
}
