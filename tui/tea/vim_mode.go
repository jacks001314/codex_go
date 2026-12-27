package tea

import (
	keymsg "codex_go/tui/keymsg"
	"github.com/rivo/uniseg"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// vimReplaceRecoveryEntry records one replace-mode keystroke so Backspace can
// restore the overwritten rune (or remove an appended rune), mirroring Rust
// #42194 replace recovery.
type vimReplaceRecoveryEntry struct {
	replacement    rune
	original       rune
	appended       bool
	absorbedPrefix bool
}

// shouldHandleVimInsertEscape mirrors Rust TextArea::should_handle_vim_insert_escape:
// Vim consumes Esc in insert/replace mode and while an operator waits for its
// motion, so these states must keep Esc away from backtrack handling.
func (m *Model) shouldHandleVimInsertEscape() bool {
	if m == nil || !m.vimMode {
		return false
	}
	return m.vimInsert || m.isVimReplaceMode() || m.vimPendingReplace || m.vimPendingFind ||
		m.vimPendingOp != "" || m.vimPendingObject != "" || m.vimCountActiveAt(m.currentTime())
}

// vimSearchRange is a byte-offset match range in the composer draft.
type vimSearchRange struct {
	Start int
	End   int
}

// The Vim bindings drive the shared composer edit history so one transaction
// model covers normal-mode commands and insert sessions.
func (m *Model) vimBeginEdit() bool { return m.beginEdit() }

func (m *Model) vimCommitEdit() { m.commitEdit() }

func (m *Model) vimFinishEdit(startedHere bool) { m.finishEdit(startedHere) }

func (m *Model) vimApplyUndo() bool { return m.applyUndo() }

func (m *Model) vimApplyRedo() bool { return m.applyRedo() }

// enterVimInsertAfterSubmission returns the composer to Vim Insert mode after a
// submission or draft transition when Vim is enabled, clearing pending
// operators (Rust #41921: fresh Vim drafts start in Insert).
func (m *Model) enterVimInsertAfterSubmission() {
	if m == nil || !m.vimMode {
		return
	}
	m.vimInsert = true
	m.vimPendingOp = ""
	m.vimPendingObject = ""
	m.vimPendingFind = false
	m.vimPendingReplace = false
	m.clearVimCount()
	m.clearVimFindChange()
}

// vimCountActiveAt mirrors Rust VimCounts::active at a caller-supplied time.
// A bare count expires ten seconds after the last digit; once an operator is
// pending the deadline is frozen so the operator can wait indefinitely.
func (m *Model) vimCountActiveAt(now time.Time) bool {
	if m == nil || (m.vimCountDigits == 0 && m.vimCountOperator == 0) {
		return false
	}
	return m.vimCountExpires.IsZero() || now.Before(m.vimCountExpires)
}

// vimCountValueAt mirrors Rust VimCounts::value: digits and operator counts
// multiply and saturate at 999.
func (m *Model) vimCountValueAt(now time.Time) int {
	if !m.vimCountActiveAt(now) {
		return 1
	}
	digits := m.vimCountDigits
	if digits < 1 {
		digits = 1
	}
	operator := m.vimCountOperator
	if operator < 1 {
		operator = 1
	}
	value := digits * operator
	if value > 999 {
		value = 999
	}
	return value
}

// vimCountValue returns the active count prefix (at least 1), saturating at
// 999 like Rust's VimCounts (#66562).
func (m *Model) vimCountValue() int {
	return m.vimCountValueAt(m.currentTime())
}

// clearVimCount discards any numeric prefix.
func (m *Model) clearVimCount() {
	if m == nil {
		return
	}
	m.vimCountDigits = 0
	m.vimCountOperator = 0
	m.vimCountExpires = time.Time{}
}

// startVimOperatorCount moves a bare count onto the pending operator, matching
// Rust VimCounts::start_operator. The deadline is cleared while operator pending.
func (m *Model) startVimOperatorCount(now time.Time) {
	if m == nil {
		return
	}
	if !m.vimCountActiveAt(now) {
		m.clearVimCount()
		return
	}
	m.vimCountOperator = m.vimCountDigits
	m.vimCountDigits = 0
	m.vimCountExpires = time.Time{}
}

// consumeVimCount consumes an unmodified digit 1-9 as a Vim count prefix in
// Normal mode or with an operator pending. A leading zero remains
// move_line_start, matching Rust VimCounts.
func (m *Model) consumeVimCount(msg keymsg.KeyMsg, keySpec string) bool {
	if m == nil || !m.vimMode || m.vimInsert || m.isVimReplaceMode() || m.vimSearchMode || m.vimPendingReplace || m.vimPendingFind || m.vimPendingObject != "" {
		return false
	}
	now := m.currentTime()
	if !m.vimCountActiveAt(now) {
		m.clearVimCount()
	}
	if msg.Alt || msg.Mod != 0 || msg.Paste || msg.Type != keymsg.KeyRunes || len(msg.Runes) != 1 {
		return false
	}
	r := msg.Runes[0]
	if r < '0' || r > '9' {
		return false
	}
	if r == '0' && m.vimCountDigits == 0 {
		return false
	}
	_ = keySpec
	next := m.vimCountDigits*10 + int(r-'0')
	if next > 999 {
		next = 999
	}
	m.vimCountDigits = next
	if m.vimPendingOp == "" {
		m.vimCountExpires = now.Add(10 * time.Second)
	} else {
		m.vimCountExpires = time.Time{}
	}
	return true
}

func (m *Model) startVimInsert(position string) {
	if m == nil {
		return
	}
	m.vimBeginEdit()
	value := m.composer.Value()
	offset := m.vimValueByteOffset()
	switch position {
	case "after":
		offset = m.vimNextAtomic(value, offset)
		m.vimSetCursorAtByteOffset(offset)
	case "line_start":
		m.vimSetCursorAtByteOffset(m.vimFirstNonBlankOfCurrentLine(value))
	case "line_end":
		m.vimSetCursorAtByteOffset(vimEndOfLine(value, offset))
	case "open_above":
		bol := vimBeginningOfLine(value, offset)
		next := value[:bol] + "\n" + value[bol:]
		m.composer.SetValue(next)
		m.composerElements = transformComposerElements(m.composerElements, value, next)
		m.vimSetCursorAtByteOffset(bol)
	case "open_below":
		eol := vimEndOfLine(value, offset)
		insertAt := eol
		cursor := eol
		if eol < len(value) {
			insertAt = eol + 1
			cursor = insertAt
		} else {
			cursor = insertAt + 1
		}
		next := value[:insertAt] + "\n" + value[insertAt:]
		m.composer.SetValue(next)
		m.composerElements = transformComposerElements(m.composerElements, value, next)
		m.vimSetCursorAtByteOffset(cursor)
	}
	m.vimInsert = true
}

// vimRangeForMotion mirrors Rust range_for_motion for line/vertical/horizontal
// targets. Vertical targets are linewise and count+1 lines for Down.
func (m *Model) vimRangeForMotion(target string, motion vimMotion, count int) (int, int, bool) {
	value := m.composer.Value()
	if target == "line" {
		start, end := m.vimCountedLines(value, m.vimValueByteOffset(), count)
		return start, end, start < end || count > 1
	}
	if motion == vimMotionUp || motion == vimMotionDown {
		start, end := m.vimVerticalLinewiseRange(value, motion, count)
		return start, end, start < end || count > 1
	}
	origin := m.vimValueByteOffset()
	targetPos := m.vimTargetForMotion(motion, count)
	if origin == targetPos {
		return 0, 0, false
	}
	if targetPos < origin {
		return targetPos, origin, true
	}
	return origin, targetPos, true
}

func (m *Model) vimVerticalLinewiseRange(value string, motion vimMotion, count int) (int, int) {
	offset := m.vimValueByteOffset()
	bol := vimBeginningOfLine(value, offset)
	eol := vimEndOfLine(value, offset)
	currentEnd := eol
	if eol < len(value) {
		currentEnd++
	}
	if motion == vimMotionDown {
		return m.vimCountedLines(value, offset, count+1)
	}
	start := bol
	limit := len(value)
	if count > limit {
		count = limit
	}
	for i := 0; i < count; i++ {
		if start == 0 {
			break
		}
		start = vimBeginningOfLine(value, start-1)
	}
	return start, currentEnd
}

func (m *Model) vimExpandRangeToElements(start int, end int) (int, int) {
	changed := true
	for changed {
		changed = false
		for _, element := range m.composerElements {
			if element.Start < end && element.End > start {
				if element.Start < start {
					start = element.Start
					changed = true
				}
				if element.End > end {
					end = element.End
					changed = true
				}
			}
		}
	}
	return start, end
}

func (m *Model) vimReplaceRangeRaw(start int, end int, replacement string) {
	value := m.composer.Value()
	if start < 0 {
		start = 0
	}
	if end > len(value) {
		end = len(value)
	}
	if start > end {
		start, end = end, start
	}
	next := value[:start] + replacement + value[end:]
	m.composer.SetValue(next)
	m.composerElements = transformComposerElements(m.composerElements, value, next)
}

func (m *Model) vimSetLinewiseRegister(value string, start int, end int) {
	if end < start {
		end = start
	}
	if end > len(value) {
		end = len(value)
	}
	text := value[start:end]
	m.vimCaptureRegister(value, start, end, text, true)
}

func (m *Model) vimApplyOperatorToRange(op string, start int, end int) bool {
	if start > end {
		start, end = end, start
	}
	start, end = m.vimExpandRangeToElements(start, end)
	value := m.composer.Value()
	if start < 0 {
		start = 0
	}
	if end > len(value) {
		end = len(value)
	}
	if start >= end {
		if op == "c" {
			m.vimSetCursorAtByteOffset(start)
			m.vimInsert = true
			return false
		}
		return false
	}
	switch op {
	case "d":
		m.vimCaptureRegister(value, start, end, value[start:end], false)
		m.vimReplaceRangeRaw(start, end, "")
		m.vimSetCursorAtByteOffset(start)
		m.vimRecordSemanticEdit("d", "motion", vimMotionRight, 1, "")
		return true
	case "y":
		m.vimCaptureRegister(value, start, end, value[start:end], false)
		m.vimSetCursorAtByteOffset(start)
		return false
	case "c":
		m.vimCaptureRegister(value, start, end, value[start:end], false)
		m.vimReplaceRangeRaw(start, end, "")
		m.vimSetCursorAtByteOffset(start)
		m.vimInsert = true
		m.vimRecordSemanticEdit("c", "motion", vimMotionRight, 1, "")
		return true
	}
	return false
}

// applyVimEdit mirrors Rust TextArea::apply_vim_editor_action for the counted
// operator core. It returns true when the buffer changed.
func (m *Model) applyVimEdit(op string, targetKind string, motion vimMotion, count int, pendingOp string) bool {
	if m == nil {
		return false
	}
	if count < 1 {
		count = 1
	}
	value := m.composer.Value()
	origin := m.vimValueByteOffset()
	isChange := op == "c"
	priorLen := len(value)

	// Character and line-end targets are dispatched with Rust's target upgrade.
	if targetKind == "character" {
		if count > 1 && origin < vimEndOfLine(value, origin) {
			targetKind = "motion"
			motion = vimMotionRight
		} else {
			if origin < vimEndOfLine(value, origin) {
				end := m.vimNextAtomic(value, origin)
				eol := vimEndOfLine(value, origin)
				if end > eol {
					end = eol
				}
				m.vimApplyOperatorToRange(op, origin, end)
			} else if isChange {
				m.vimInsert = true
			}
			m.vimRecordSemanticEdit(op, "character", motion, count, pendingOp)
			return len(m.composer.Value()) != priorLen || isChange
		}
	}
	if targetKind == "line_end" {
		if count > 1 {
			targetKind = "motion"
			motion = vimMotionLineEnd
		} else {
			eol := vimEndOfLine(value, origin)
			if origin < eol {
				m.vimApplyOperatorToRange(op, origin, eol)
			}
			if isChange {
				m.vimInsert = true
			}
			m.vimRecordSemanticEdit(op, "line_end", motion, count, pendingOp)
			return len(m.composer.Value()) != priorLen || isChange
		}
	}

	// Linewise/vertical special cases.
	if count == 1 && targetKind == "line" {
		start := vimBeginningOfLine(value, origin)
		eol := vimEndOfLine(value, origin)
		end := eol
		if eol < len(value) {
			end = eol + 1
		}
		switch op {
		case "d":
			m.vimCaptureRegister(value, start, end, value[start:end], true)
			m.vimReplaceRangeRaw(start, end, "")
			m.vimSetCursorAtByteOffset(start)
		case "y":
			m.vimCaptureRegister(value, start, end, value[start:end], true)
		case "c":
			m.vimCaptureRegister(value, start, eol, value[start:eol], false)
			m.vimReplaceRangeRaw(start, eol, "")
			m.vimSetCursorAtByteOffset(start)
			m.vimInsert = true
		}
		m.vimRecordSemanticEdit(op, "line", 0, count, pendingOp)
		return len(m.composer.Value()) != priorLen
	}
	if isChange && targetKind == "motion" && motion == vimMotionWordForward {
		var destination int
		if origin < len(value) {
			r, _ := utf8.DecodeRuneInString(value[origin:])
			if !unicode.IsSpace(r) {
				end := origin
				for i := 0; i < count; i++ {
					next := vimEndOfNextWordFrom(value, end)
					if next == end {
						break
					}
					end = next
				}
				destination = end
			} else if count == 1 {
				destination = vimBeginningOfNextWord(value, origin)
				if eol := vimEndOfLine(value, origin); destination > eol {
					destination = eol
				}
			} else {
				m.moveVimCounted(vimMotionWordForward, count)
				destination = m.vimValueByteOffset()
				m.vimSetCursorAtByteOffset(origin)
			}
		}
		if destination > origin {
			m.vimApplyOperatorToRange("c", origin, destination)
		} else {
			m.vimInsert = true
		}
		m.vimRecordSemanticEdit("c", "motion", vimMotionWordForward, count, pendingOp)
		return len(m.composer.Value()) != priorLen || isChange
	}

	vertical := targetKind == "motion" && (motion == vimMotionUp || motion == vimMotionDown)
	if isChange && vertical {
		if (motion == vimMotionUp && vimBeginningOfLine(value, origin) == 0) ||
			(motion == vimMotionDown && vimEndOfLine(value, origin) == len(value)) {
			m.vimRecordSemanticEdit(op, "motion", motion, count, pendingOp)
			return false
		}
	}
	start, end, ok := m.vimRangeForMotion(targetKind, motion, count)
	if !ok {
		if isChange && motion == vimMotionLineEnd {
			m.vimInsert = true
		}
		return false
	}
	if count == 1 && isChange && vertical {
		retainNewline := end < len(value) && end > start && value[end-1] == '\n'
		start, end = m.vimExpandRangeToElements(start, end)
		m.vimCaptureRegister(value, start, end, value[start:end], true)
		m.vimReplaceRangeRaw(start, end, "")
		if retainNewline {
			m.vimReplaceRangeRaw(start, start, "\n")
			m.vimSetCursorAtByteOffset(start)
		} else {
			m.vimSetCursorAtByteOffset(start)
		}
		m.vimInsert = true
		m.vimRecordSemanticEdit("c", "motion", motion, count, pendingOp)
		return true
	}
	if count > 1 && (vertical || targetKind == "line") {
		switch op {
		case "y":
			m.vimSetLinewiseRegister(value, start, end)
		case "d":
			m.vimSetLinewiseRegister(value, start, end)
			m.vimReplaceRangeRaw(start, end, "")
			m.vimSetCursorAtByteOffset(start)
		case "c":
			selectedFinalEmpty := false
			if end == len(value) {
				if motion == vimMotionUp {
					selectedFinalEmpty = origin == len(value)
				} else {
					newlines := strings.Count(value[start:end], "\n")
					extra := 0
					if motion == vimMotionDown {
						extra = 1
					}
					selectedFinalEmpty = count+extra > newlines
				}
			} else if motion == vimMotionDown || motion == vimMotionUp {
				// Non-final ranges retain the line break in the buffer; Rust's
				// final-empty marker only applies at the buffer tail.
			}
			registerEnd := end
			if selectedFinalEmpty && registerEnd < len(value)+1 {
				// Rust's register capture includes one additional newline for a
				// selected final empty line.
				if registerEnd == len(value) && strings.HasSuffix(value[:registerEnd], "\n") {
					registerEnd++
				}
			}
			if registerEnd > len(value) {
				registerEnd = len(value)
			}
			m.vimSetLinewiseRegister(value, start, registerEnd)
			rawEnd := end
			if rawEnd > start && value[rawEnd-1] == '\n' && !selectedFinalEmpty {
				rawEnd--
			}
			rawStart, rawEnd := m.vimExpandRangeToElements(start, rawEnd)
			m.vimReplaceRangeRaw(rawStart, rawEnd, "")
			m.vimSetCursorAtByteOffset(start)
			m.vimInsert = true
		}
		m.vimRecordSemanticEdit(op, "motion", motion, count, pendingOp)
		return len(m.composer.Value()) != priorLen
	}
	changed := m.vimApplyOperatorToRange(op, start, end)
	if isChange {
		m.vimInsert = true
	}
	m.vimRecordSemanticEdit(op, "motion", motion, count, pendingOp)
	return changed || isChange
}

func (m *Model) vimRecordSemanticEdit(op string, target string, motion vimMotion, count int, pending string) {
	if m == nil || m.vimApplyingFindEdit || op == "y" {
		// A pure yank is not a dot-repeatable change.
		return
	}
	m.vimHasLastEditorEdit = true
	m.vimLastEditorOp = op
	m.vimLastEditorTarget = target
	m.vimLastEditorMotion = motion
	m.vimLastEditorCount = count
	m.vimLastEditorPending = pending
	m.vimHasLastDelete = false
	m.vimLastDeleteWord = false
	m.vimHasLastReplace = false
	m.vimHasLastPaste = false
	m.vimHasLastToggleCase = false
	m.clearVimFindChange()
}

type vimMotion int

const (
	vimMotionLeft vimMotion = iota
	vimMotionRight
	vimMotionUp
	vimMotionDown
	vimMotionWordForward
	vimMotionWordBackward
	vimMotionWordEnd
	vimMotionLineStart
	vimMotionLineEnd
)

const vimWordSeparators = "`~!@#$%^&*()-=+[{]}\\|;:'\",.<>/?"

func vimBeginningOfLine(value string, pos int) int {
	if pos <= 0 {
		return 0
	}
	if pos > len(value) {
		pos = len(value)
	}
	if i := strings.LastIndex(value[:pos], "\n"); i >= 0 {
		return i + 1
	}
	return 0
}

func vimEndOfLine(value string, pos int) int {
	if pos < 0 {
		pos = 0
	}
	if pos >= len(value) {
		return len(value)
	}
	if i := strings.IndexByte(value[pos:], '\n'); i >= 0 {
		return pos + i
	}
	return len(value)
}

func (m *Model) vimBeginningOfCurrentLine(value string) int {
	return vimBeginningOfLine(value, m.vimValueByteOffset())
}

func (m *Model) vimEndOfCurrentLine(value string) int {
	return vimEndOfLine(value, m.vimValueByteOffset())
}

func (m *Model) vimFirstNonBlankOfCurrentLine(value string) int {
	bol := m.vimBeginningOfCurrentLine(value)
	eol := m.vimEndOfCurrentLine(value)
	for offset, r := range value[bol:eol] {
		if !unicode.IsSpace(r) {
			return bol + offset
		}
	}
	return eol
}

func (m *Model) vimPrevAtomic(value string, pos int) int {
	if pos <= 0 {
		return 0
	}
	if pos > len(value) {
		pos = len(value)
	}
	for _, element := range m.composerElements {
		if pos > element.Start && pos <= element.End {
			return element.Start
		}
	}
	// uniseg reports positions relative to the slice; scan a bounded prefix
	// ending at pos and take the last grapheme boundary strictly before pos.
	start := 0
	// Lines do not merge a preceding newline into a grapheme, but scanning
	// from the line start keeps clusters correct and bounded.
	start = vimBeginningOfLine(value, pos)
	g := uniseg.NewGraphemes(value[start:pos])
	last := start
	for g.Next() {
		_, end := g.Positions()
		absolute := start + end
		if absolute >= pos {
			break
		}
		last = absolute
	}
	for _, element := range m.composerElements {
		if last > element.Start && last < element.End {
			return element.Start
		}
	}
	return last
}

func (m *Model) vimNextAtomic(value string, pos int) int {
	if pos < 0 {
		pos = 0
	}
	if pos >= len(value) {
		return len(value)
	}
	for _, element := range m.composerElements {
		if pos >= element.Start && pos < element.End {
			return element.End
		}
	}
	g := uniseg.NewGraphemes(value[pos:])
	if g.Next() {
		_, end := g.Positions()
		absolute := pos + end
		for _, element := range m.composerElements {
			if absolute > element.Start && absolute < element.End {
				return element.End
			}
		}
		return absolute
	}
	return len(value)
}

func vimIsWordSeparator(r rune) bool {
	return strings.ContainsRune(vimWordSeparators, r)
}

func vimIsWordRune(r rune) bool {
	return !unicode.IsSpace(r) && !vimIsWordSeparator(r)
}

func vimWordStartForwardAt(value string, pos int) int {
	if pos < 0 {
		pos = 0
	}
	// Skip whitespace.
	for pos < len(value) {
		r, size := utf8.DecodeRuneInString(value[pos:])
		if !unicode.IsSpace(r) {
			break
		}
		pos += size
	}
	if pos >= len(value) {
		return len(value)
	}
	return pos
}

func vimEndOfNextWordFrom(value string, pos int) int {
	if pos < 0 {
		pos = 0
	}
	// Skip leading whitespace.
	for pos < len(value) {
		r, size := utf8.DecodeRuneInString(value[pos:])
		if !unicode.IsSpace(r) {
			break
		}
		pos += size
	}
	if pos >= len(value) {
		return len(value)
	}
	r, size := utf8.DecodeRuneInString(value[pos:])
	if vimIsWordSeparator(r) {
		// Consecutive punctuation forms its own word piece.
		for pos < len(value) {
			rr, ss := utf8.DecodeRuneInString(value[pos:])
			if !vimIsWordSeparator(rr) {
				break
			}
			pos += ss
		}
		return pos
	}
	// A word/non-separator run ends at whitespace or punctuation.
	_ = size
	for pos < len(value) {
		rr, ss := utf8.DecodeRuneInString(value[pos:])
		if unicode.IsSpace(rr) || vimIsWordSeparator(rr) {
			break
		}
		pos += ss
	}
	return pos
}

func vimEndOfNextWord(value string, pos int) int {
	end := vimEndOfNextWordFrom(value, pos)
	if end == pos && end < len(value) {
		// Move one grapheme if no non-whitespace follows within this call.
		return pos
	}
	return end
}

func vimBeginningOfNextWord(value string, pos int) int {
	if pos < 0 {
		pos = 0
	}
	if ws := vimWordStartForwardAt(value, pos); ws != pos {
		return ws
	}
	end := vimEndOfNextWordFrom(value, pos)
	for end < len(value) {
		r, size := utf8.DecodeRuneInString(value[end:])
		if !unicode.IsSpace(r) {
			return end
		}
		end += size
	}
	return len(value)
}

func vimBeginningOfPreviousWord(value string, pos int) int {
	if pos <= 0 {
		return 0
	}
	if pos > len(value) {
		pos = len(value)
	}
	prefix := value[:pos]
	firstNonWS := len(prefix)
	for i := len(prefix); i > 0; {
		r, size := utf8.DecodeLastRuneInString(prefix[:i])
		if !unicode.IsSpace(r) {
			firstNonWS = i - size
			break
		}
		i -= size
	}
	if firstNonWS == len(prefix) {
		return 0
	}
	// Find the beginning of the whitespace-delimited run.
	runStart := 0
	for i := firstNonWS; i > 0; {
		r, size := utf8.DecodeLastRuneInString(prefix[:i])
		if unicode.IsSpace(r) {
			runStart = i
			break
		}
		i -= size
	}
	if runStart >= firstNonWS {
		return runStart
	}
	// First rune after runStart.
	_, size := utf8.DecodeRuneInString(prefix[runStart:])
	runEnd := firstNonWS + size
	return vimPreviousWordPieceStart(prefix, runStart, runEnd)
}

func vimPreviousWordPieceStart(prefix string, runStart int, runEnd int) int {
	// Determine separator class of the last rune in the run.
	last := runEnd
	if last > len(prefix) {
		last = len(prefix)
	}
	if last <= runStart {
		return runStart
	}
	prev := last
	for prev > runStart {
		_, size := utf8.DecodeLastRuneInString(prefix[runStart:prev])
		prev -= size
		if prev < runStart {
			prev = runStart
		}
		r, _ := utf8.DecodeRuneInString(prefix[prev:])
		if vimIsWordSeparator(r) {
			sep := r
			for prev > runStart {
				_, size2 := utf8.DecodeLastRuneInString(prefix[runStart:prev])
				prev2 := prev - size2
				rr, _ := utf8.DecodeRuneInString(prefix[prev2:])
				if vimIsWordSeparator(rr) != vimIsWordSeparator(sep) {
					break
				}
				prev = prev2
			}
			return prev
		}
		// Non-separator piece; punctuation is also a boundary.
		if !vimIsWordSeparator(r) {
			for prev > runStart {
				_, size2 := utf8.DecodeLastRuneInString(prefix[runStart:prev])
				prev2 := prev - size2
				rr, _ := utf8.DecodeRuneInString(prefix[prev2:])
				if unicode.IsSpace(rr) || vimIsWordSeparator(rr) {
					break
				}
				prev = prev2
			}
			return prev
		}
	}
	return runStart
}

func (m *Model) vimWordEndExclusive(value string, pos int) int {
	end := vimEndOfNextWordFrom(value, pos)
	target := end
	if end > pos {
		target = m.vimPrevAtomic(value, end)
	}
	if target == pos && end < len(value) {
		return vimEndOfNextWordFrom(value, end)
	}
	return target
}

func (m *Model) vimWordEndCursor(value string, pos int) int {
	end := vimEndOfNextWordFrom(value, pos)
	target := end
	if end > pos {
		target = m.vimPrevAtomic(value, end)
	}
	if target == pos && end < len(value) {
		return vimEndOfNextWordFrom(value, end)
	}
	if end > pos {
		return m.vimPrevAtomic(value, end)
	}
	return end
}

func (m *Model) vimLineEndCursor(value string, pos int) int {
	bol := vimBeginningOfLine(value, pos)
	eol := vimEndOfLine(value, pos)
	if eol > bol {
		return m.vimPrevAtomic(value, eol)
	}
	return eol
}

// vimCountedLines returns the full byte range covering count logical lines
// starting at the beginning of the current line, including each trailing
// newline and matching Rust VimCounts::vim_counted_lines.
func (m *Model) vimCountedLines(value string, start int, count int) (int, int) {
	if start < 0 {
		start = 0
	}
	if start > len(value) {
		start = len(value)
	}
	bol := vimBeginningOfLine(value, start)
	end := bol
	limit := len(value) + 1
	if count > limit {
		count = limit
	}
	for i := 0; i < count; i++ {
		eol := vimEndOfLine(value, end)
		end = eol
		if eol < len(value) {
			end++
		}
		if end >= len(value) {
			end = len(value)
			break
		}
	}
	return bol, end
}

func (m *Model) moveVimCounted(motion vimMotion, count int) {
	if m == nil {
		return
	}
	if count < 1 {
		count = 1
	}
	value := m.composer.Value()
	if motion == vimMotionLineEnd {
		if count > 1 {
			_, end := m.vimCountedLines(value, m.vimValueByteOffset(), count-1)
			m.vimSetCursorAtByteOffset(end)
			value = m.composer.Value()
		}
		m.vimSetCursorAtByteOffset(m.vimLineEndCursor(value, m.vimValueByteOffset()))
		return
	}
	limit := len(value) + 1
	if count > limit {
		count = limit
	}
	for i := 0; i < count; i++ {
		before := m.vimValueByteOffset()
		value = m.composer.Value()
		switch motion {
		case vimMotionLeft:
			bol := vimBeginningOfLine(value, before)
			m.vimSetCursorAtByteOffset(m.vimPrevAtomic(value, before))
			if m.vimValueByteOffset() < bol {
				m.vimSetCursorAtByteOffset(bol)
			}
		case vimMotionRight:
			eol := vimEndOfLine(value, before)
			end := m.vimNextAtomic(value, before)
			if end > eol {
				end = eol
			}
			if end > before {
				m.vimSetCursorAtByteOffset(end)
			}
		case vimMotionUp:
			m.composer.CursorUp()
		case vimMotionDown:
			m.composer.CursorDown()
		case vimMotionWordForward:
			m.vimSetCursorAtByteOffset(vimBeginningOfNextWord(value, before))
		case vimMotionWordBackward:
			m.vimSetCursorAtByteOffset(vimBeginningOfPreviousWord(value, before))
		case vimMotionWordEnd:
			m.vimSetCursorAtByteOffset(m.vimWordEndCursor(value, before))
		case vimMotionLineStart:
			m.vimSetCursorAtByteOffset(vimBeginningOfLine(value, before))
		default:
			return
		}
		if m.vimValueByteOffset() == before {
			break
		}
	}
}

// vimTargetForMotion returns the exclusive target byte offset for an operator.
func (m *Model) vimTargetForMotion(motion vimMotion, count int) int {
	value := m.composer.Value()
	origin := m.vimValueByteOffset()
	if count < 1 {
		count = 1
	}
	if count > 1 {
		if motion == vimMotionRight {
			pos := origin
			eol := vimEndOfLine(value, origin)
			for i := 0; i < count; i++ {
				next := m.vimNextAtomic(value, pos)
				if next > eol {
					next = eol
				}
				if next <= pos {
					break
				}
				pos = next
			}
			return pos
		}
		if motion == vimMotionWordForward {
			m.moveVimCounted(motion, count-1)
			pos := m.vimValueByteOffset()
			value = m.composer.Value()
			target := vimBeginningOfNextWord(value, pos)
			if eol := vimEndOfLine(value, pos); target > eol {
				target = eol
			}
			m.vimSetCursorAtByteOffset(origin)
			return target
		}
		// Save the origin before moving. Re-evaluating LineEnd from the bytes
		// would clamp the motion back to the starting line.
		original := origin
		m.moveVimCounted(motion, count)
		target := m.vimValueByteOffset()
		value = m.composer.Value()
		switch motion {
		case vimMotionLineEnd:
			target = vimEndOfLine(value, target)
		case vimMotionWordEnd:
			target = m.vimNextAtomic(value, target)
			if target > len(value) {
				target = len(value)
			}
		}
		_ = original
		m.vimSetCursorAtByteOffset(origin)
		return target
	}
	switch motion {
	case vimMotionLeft:
		return m.vimPrevAtomic(value, origin)
	case vimMotionRight:
		end := m.vimNextAtomic(value, origin)
		if eol := vimEndOfLine(value, origin); end > eol {
			return eol
		}
		return end
	case vimMotionWordForward:
		return vimBeginningOfNextWord(value, origin)
	case vimMotionWordBackward:
		return vimBeginningOfPreviousWord(value, origin)
	case vimMotionWordEnd:
		return m.vimWordEndExclusive(value, origin)
	case vimMotionLineStart:
		return vimBeginningOfLine(value, origin)
	case vimMotionLineEnd:
		return vimEndOfLine(value, origin)
	case vimMotionUp, vimMotionDown:
		return origin
	}
	return origin
}

// applyVimModeKey dispatches Vim normal/insert mode keys when /vim is enabled
// (m.vimMode), mirroring Rust's bottom_pane/chat_composer.rs Vim support. In
// normal mode the registered vim_normal actions are handled through the
// resolved keymap: insert-entering (i/a/A/I/o/O/s/C), motions
// (h/l/k/j/w/b/e/0/$), edits (x/D), line yank (Y) + paste (p), and the dd/yy
// line-operator repeats. In insert mode keys type normally until Esc returns
// to normal mode. When Vim mode is off, or a modal/popup is active, the key
// is not handled here.
func (m *Model) applyVimModeKey(msg keymsg.KeyMsg, keySpec string) bool {
	if m == nil || !m.vimMode || m.modal != nil || m.overlay != nil || m.slashPopup.Active || m.skillPopup.Active {
		return false
	}
	if m.consumeVimCount(msg, keySpec) {
		return true
	}
	// Rust #41586: while a Vim search query is being entered, typed runes
	// accumulate into the query, Enter performs the search and Esc cancels it.
	if m.vimSearchMode {
		if keySpec == "esc" {
			m.cancelVimSearch()
			return true
		}
		if keySpec == "backspace" {
			// Rust #41921: Backspace on an empty query cancels the search and any
			// pending operator without changing the draft; otherwise it removes
			// the last query character.
			if m.vimSearchQuery == "" {
				m.cancelVimSearch()
				return true
			}
			query := []rune(m.vimSearchQuery)
			m.vimSearchQuery = string(query[:len(query)-1])
			return true
		}
		if keySpec == "enter" {
			m.executeVimSearch()
			return true
		}
		if msg.Type == keymsg.KeyRunes && len(msg.Runes) == 1 {
			m.vimSearchQuery += string(msg.Runes[0])
		}
		return true
	}
	// Rust #39661: a pending `r` replacement consumes the next typed
	// character, replacing the grapheme under the cursor while remaining in
	// normal mode. Esc cancels the pending replacement.
	if m.vimPendingReplace {
		m.vimPendingReplace = false
		if keySpec == "esc" {
			return true
		}
		if msg.Type == keymsg.KeyRunes && len(msg.Runes) == 1 {
			m.replaceVimCharAtCursor(msg.Runes[0])
		} else if keySpec == "enter" {
			m.replaceVimCharAtCursor('\n')
		}
		return true
	}
	// A pending find/till motion (f/F/t/T) consumes the next typed character as
	// the search target, mirroring Rust vim_commands.rs VimPending::Find.
	if m.vimPendingFind {
		if msg.Type == keymsg.KeyRunes && len(msg.Runes) == 1 {
			m.resolveVimFind(msg.Runes[0])
		} else if keySpec == "esc" {
			m.clearVimFind()
			m.cancelVimOperator()
		}
		return true
	}
	// The `gg` buffer-top jump chord (Rust #40958 vim_commands.rs jump_top):
	// a pending `g` is completed by a second `g`; any other key cancels the
	// chord and lets the current key be dispatched normally below.
	if m.vimPendingG {
		m.vimPendingG = false
		if keySpec == "g" {
			m.jumpToVimBufferLine(false)
			return true
		}
		// The buffer-top chord did not complete. Clear any count it carried and
		// let the current key dispatch normally below.
		m.clearVimCount()
	}
	// Vim replace mode (R, Rust #42194): typed characters overwrite the draft
	// under the cursor and advance; Esc returns to normal mode.
	if m.isVimReplaceMode() {
		switch {
		case keySpec == "esc" || keySpec == "escape":
			m.recordVimReplaceChange()
			m.vimCommitEdit()
			m.vimReplaceMode = false
			m.clearVimReplaceRecovery()
		case msg.Type == keymsg.KeyRunes && len(msg.Runes) == 1:
			m.replaceVimCharAdvancing(msg.Runes[0])
			m.absorbVimReplacePromptPrefix()
		case keySpec == "enter":
			m.replaceVimCharAdvancing('\n')
		case keySpec == "backspace":
			if !m.backspaceVimReplacePromptPrefix() {
				m.restoreVimReplacedCharacter()
			}
		case keySpec == "left":
			m.vimCursorLeft()
		}
		return true
	}
	if m.vimInsert {
		if keySpec == "esc" {
			m.applyVimInsertEscape()
			return true
		}
		if m.vimFindChangeRecording {
			switch {
			case msg.Type == keymsg.KeyRunes:
				m.vimLastFindInsertText = append(m.vimLastFindInsertText, msg.Runes...)
			case msg.Type == keymsg.KeyBackspace && len(m.vimLastFindInsertText) > 0:
				m.vimLastFindInsertText = m.vimLastFindInsertText[:len(m.vimLastFindInsertText)-1]
			}
		}
		// Insert mode types normally.
		return false
	}
	// Normal mode: a pending operator (d / y / c) waits for a motion, a text
	// object, or its repeat key (dd / yy / cc).
	if m.vimPendingOp != "" {
		if m.vimPendingObject != "" {
			if m.applyVimOperatorTextObject(keySpec) {
				m.vimPendingOp = ""
				return true
			}
			m.vimPendingOp = ""
			m.vimPendingObject = ""
			m.clearVimCount()
			return true
		}
		if keySpec == m.vimPendingOp {
			m.applyVimLineOperatorRepeat()
			return true
		}
		switch {
		case keySpec == "i":
			m.vimPendingObject = "inner"
			return true
		case keySpec == "a":
			m.vimPendingObject = "around"
			return true
		case keySpec == "esc":
			m.cancelVimOperator()
			return true
		case keySpec == "g":
			m.vimPendingG = true
			return true
		case keySpec == "shift-g":
			m.jumpToVimBufferLine(true)
			return true
		case m.keyMatches("vim_search", "forward", keySpec):
			m.startVimSearch(true, m.vimPendingOp)
			return true
		case m.keyMatches("vim_search", "backward", keySpec):
			m.startVimSearch(false, m.vimPendingOp)
			return true
		case m.keyMatches("vim_search", "next", keySpec):
			m.jumpVimSearchMatch(true)
			return true
		case m.keyMatches("vim_search", "previous", keySpec):
			m.jumpVimSearchMatch(false)
			return true
		case m.vimOperatorMotion(keySpec):
			return true
		default:
			// Rust consumes an unrecognized operator motion and cancels both the
			// pending operator and any count without inserting the key.
			m.cancelVimOperator()
			return true
		}
	}
	// Buffer-jump motions in normal mode (Rust #40958): `gg` jumps to the
	// first buffer line (a two-key chord started by the pending-g state), `G`
	// jumps to the last buffer line.
	if keySpec == "g" {
		m.vimPendingG = true
		return true
	}
	if keySpec == "shift-g" {
		m.jumpToVimBufferLine(true)
		return true
	}
	switch {
	case m.keyMatches("vim_normal", "undo", keySpec):
		m.vimApplyUndo()
	case m.keyMatches("vim_normal", "redo", keySpec):
		m.vimApplyRedo()
	case m.keyMatches("vim_normal", "enter_insert", keySpec):
		m.startVimInsert("cursor")
	case m.keyMatches("vim_normal", "append_after_cursor", keySpec):
		m.startVimInsert("after")
	case m.keyMatches("vim_normal", "append_line_end", keySpec):
		m.startVimInsert("line_end")
	case m.keyMatches("vim_normal", "insert_line_start", keySpec):
		m.startVimInsert("line_start")
	case m.keyMatches("vim_normal", "open_line_below", keySpec):
		m.startVimInsert("open_below")
	case m.keyMatches("vim_normal", "open_line_above", keySpec):
		m.startVimInsert("open_above")
	case m.keyMatches("vim_normal", "substitute_char", keySpec):
		m.vimBeginEdit()
		if !m.applyVimEdit("c", "character", 0, m.vimCountValue(), "") {
			m.vimFinishEdit(false)
		}
		m.vimFinishEdit(false)
	case m.keyMatches("vim_normal", "change_to_line_end", keySpec):
		m.vimBeginEdit()
		if !m.applyVimEdit("c", "line_end", 0, m.vimCountValue(), "") {
			m.vimFinishEdit(false)
		} else {
			m.vimFinishEdit(false)
		}
	case m.keyMatches("vim_normal", "delete_char", keySpec):
		startedEdit := m.vimBeginEdit()
		changed := m.applyVimEdit("d", "character", 0, m.vimCountValue(), "")
		m.vimFinishEdit(startedEdit && changed)
	case m.keyMatches("vim_normal", "repeat_last_change", keySpec):
		count := 0
		if m.vimCountActiveAt(m.currentTime()) {
			count = m.vimCountValue()
		}
		m.clearVimCount()
		m.applyVimDotRepeat(count)
	case m.keyMatches("vim_normal", "toggle_case", keySpec):
		count := m.vimCountValue()
		m.clearVimCount()
		m.toggleVimCase(count, true)
	case m.keyMatches("vim_normal", "replace_char", keySpec):
		m.vimPendingReplace = true
	case m.keyMatches("vim_normal", "enter_replace_mode", keySpec):
		m.vimBeginEdit()
		m.vimReplaceMode = true
		m.clearVimReplaceRecovery()
	case m.keyMatches("vim_normal", "delete_to_line_end", keySpec):
		startedEdit := m.vimBeginEdit()
		changed := m.applyVimEdit("d", "line_end", 0, m.vimCountValue(), "")
		m.vimFinishEdit(startedEdit && changed)
	case m.keyMatches("vim_normal", "move_left", keySpec):
		m.moveVimCounted(vimMotionLeft, m.vimCountValue())
	case m.keyMatches("vim_normal", "move_right", keySpec):
		m.moveVimCounted(vimMotionRight, m.vimCountValue())
	case m.keyMatches("vim_normal", "move_up", keySpec):
		m.moveVimCounted(vimMotionUp, m.vimCountValue())
	case m.keyMatches("vim_normal", "move_down", keySpec):
		m.moveVimCounted(vimMotionDown, m.vimCountValue())
	case m.keyMatches("vim_normal", "move_word_forward", keySpec):
		m.moveVimCounted(vimMotionWordForward, m.vimCountValue())
	case m.keyMatches("vim_normal", "move_word_backward", keySpec):
		m.moveVimCounted(vimMotionWordBackward, m.vimCountValue())
	case m.keyMatches("vim_normal", "move_word_end", keySpec):
		m.moveVimCounted(vimMotionWordEnd, m.vimCountValue())
	case m.keyMatches("vim_normal", "move_line_start", keySpec):
		m.moveVimCounted(vimMotionLineStart, m.vimCountValue())
	case m.keyMatches("vim_normal", "move_line_end", keySpec):
		m.moveVimCounted(vimMotionLineEnd, m.vimCountValue())
	case m.keyMatches("vim_search", "forward", keySpec):
		if m.vimEmptyNormalSlashOpensCommands(msg) {
			m.vimBeginEdit()
			m.vimInsert = true
			return false
		}
		m.startVimSearch(true, "")
	case m.keyMatches("vim_search", "backward", keySpec):
		m.startVimSearch(false, "")
	case m.keyMatches("vim_search", "next", keySpec):
		m.jumpVimSearchMatch(true)
	case m.keyMatches("vim_search", "previous", keySpec):
		m.jumpVimSearchMatch(false)
	case m.keyMatches("vim_normal", "find_forward", keySpec):
		m.startVimFind(0, true, "")
	case m.keyMatches("vim_normal", "find_backward", keySpec):
		m.startVimFind(0, false, "")
	case m.keyMatches("vim_normal", "till_forward", keySpec):
		m.startVimFind(1, true, "")
	case m.keyMatches("vim_normal", "till_backward", keySpec):
		m.startVimFind(1, false, "")
	case m.keyMatches("vim_normal", "yank_line", keySpec):
		m.yankVimLines(m.vimCountValue())
	case m.keyMatches("vim_normal", "paste_after", keySpec):
		m.pasteVimAfterCursor()
	case m.keyMatches("vim_normal", "paste_before", keySpec):
		m.pasteVimBeforeCursor()
	case m.keyMatches("vim_normal", "delete_char_backward", keySpec):
		m.deleteVimCharBeforeCursorCount(m.vimCountValue())
	case m.keyMatches("vim_normal", "substitute_line", keySpec):
		m.vimBeginEdit()
		if !m.applyVimEdit("c", "line", 0, m.vimCountValue(), "") {
			m.vimFinishEdit(false)
		} else {
			m.vimFinishEdit(false)
		}
	case m.keyMatches("vim_normal", "start_delete_operator", keySpec):
		m.startVimOperatorCount(m.currentTime())
		m.vimPendingOp = "d"
	case m.keyMatches("vim_normal", "start_yank_operator", keySpec):
		m.startVimOperatorCount(m.currentTime())
		m.vimPendingOp = "y"
	case m.keyMatches("vim_normal", "start_change_operator", keySpec):
		m.startVimOperatorCount(m.currentTime())
		m.vimPendingOp = "c"
	default:
		m.clearVimCount()
		return false
	}
	if m.vimPendingOp == "" {
		m.clearVimCount()
	}
	return true
}

// vimPrevAtomicBoundary returns the previous extended-grapheme boundary on
// the current line, clamped at the line start and snapped to an atomic element
// boundary, mirroring Rust's prev_atomic_boundary used when leaving Insert mode.
func (m *Model) vimPrevAtomicBoundary(value string, offset int) int {
	if offset <= 0 || m == nil {
		return 0
	}
	lineStart := m.vimLineStartByteOffset()
	if offset <= lineStart {
		return lineStart
	}
	for _, element := range m.composerElements {
		if offset > element.Start && offset <= element.End {
			if element.Start >= lineStart {
				return element.Start
			}
			return lineStart
		}
	}
	candidate := lineStart + vimPreviousGraphemeStart(value[lineStart:offset], offset-lineStart, 0)
	if candidate < lineStart {
		return lineStart
	}
	for _, element := range m.composerElements {
		if candidate >= element.Start && candidate < element.End {
			if element.Start >= lineStart {
				return element.Start
			}
			return lineStart
		}
	}
	return candidate
}

// applyVimInsertEscape performs the Insert-mode Esc transition. Callers that
// consume Esc before Vim sees it (Rust #61710 restricted input) still restore
// normal mode through this helper.
func (m *Model) applyVimInsertEscape() bool {
	if m == nil || !m.vimMode || !m.vimInsert {
		return false
	}
	value := m.composer.Value()
	offset := m.vimValueByteOffset()
	if offset > 0 {
		m.vimSetCursorAtByteOffset(m.vimPrevAtomicBoundary(value, offset))
	}
	m.vimCommitEdit()
	m.vimInsert = false
	m.vimPendingOp = ""
	m.vimPendingObject = ""
	m.vimFindChangeRecording = false
	m.clearVimCount()
	return true
}

// vimEmptyNormalSlashOpensCommands reports whether this key is the standalone
// Normal-mode `/` that opens slash-command completion instead of a Vim search,
// mirroring Rust's chat_composer.rs #50788 guard: an unmodified `/` bound to the
// Vim search key, an empty draft, no active popup, and no pending operator.
// Rust also requires the composer's `slash_commands_enabled` config; Go's main
// composer is the only Vim composer and always accepts slash commands, so that
// term is unconditionally true here.
func (m *Model) vimEmptyNormalSlashOpensCommands(msg keymsg.KeyMsg) bool {
	if m == nil || m.vimSearchMode || m.vimInsert {
		return false
	}
	if m.vimPendingOp != "" || m.vimPendingObject != "" {
		return false
	}
	if m.mentionPopup != nil {
		return false
	}
	if !m.composerIsEmpty() {
		return false
	}
	return msg.Type == keymsg.KeyRunes && !msg.Alt && len(msg.Runes) == 1 && msg.Runes[0] == '/'
}

// vimCursorColumn returns the cursor column within the current logical line.
// The textarea's LineInfo exposes the wrapped-row start and the column offset
// within that row; their sum is the rune index of the logical line column.
func (m *Model) vimCursorColumn() int {
	info := m.composer.LineInfo()
	return info.StartColumn + info.ColumnOffset
}

// vimCurrentLine returns the logical line the cursor is on.
func (m *Model) vimCurrentLine() string {
	lines := strings.Split(m.composer.Value(), "\n")
	row := m.composer.Line()
	if row < 0 || row >= len(lines) {
		return ""
	}
	return lines[row]
}

func (m *Model) vimCursorLeft() {
	if col := m.vimCursorColumn(); col > 0 {
		m.composer.SetCursorColumn(col - 1)
	}
}

func (m *Model) vimCursorRight() {
	col := m.vimCursorColumn()
	if col < len([]rune(m.vimCurrentLine())) {
		m.composer.SetCursorColumn(col + 1)
	}
}

func (m *Model) vimCursorLineStartNonBlank() {
	line := m.vimCurrentLine()
	col := 0
	for index, r := range []rune(line) {
		if !unicode.IsSpace(r) {
			col = index
			break
		}
	}
	m.composer.SetCursorColumn(col)
}

// vimValueByteOffset returns the byte offset into the composer value of the
// cursor (sum of prior line lengths + newlines + the current column).
func (m *Model) vimValueByteOffset() int {
	lines := strings.Split(m.composer.Value(), "\n")
	offset := 0
	for i := 0; i < m.composer.Line() && i < len(lines); i++ {
		offset += len(lines[i]) + 1
	}
	row := m.composer.Line()
	if row < 0 || row >= len(lines) {
		return offset
	}
	return offset + byteOffsetForRuneIndex(lines[row], m.vimCursorColumn())
}

// deleteVimCharAtCursor removes the rune under the cursor (x / s).
func (m *Model) deleteVimCharAtCursor() {
	m.vimLastDeleteCount = 1
	value := m.composer.Value()
	offset := m.vimValueByteOffset()
	if offset >= len(value) {
		return
	}
	startedEdit := m.vimBeginEdit()
	end := vimNextGraphemeBoundary(value, offset)
	m.recordVimDelete(value[offset:end])
	m.vimCaptureRegister(value, offset, end, value[offset:end], false)
	next := value[:offset] + value[end:]
	m.composer.SetValue(next)
	m.composerElements = transformComposerElements(m.composerElements, value, next)
	m.vimSetCursorAtByteOffset(offset)
	m.vimFinishEdit(startedEdit)
}

// recordVimDelete records the last completed Vim delete for dot-repeat (`.`),
// mirroring Rust VimCommandState::last_change (#40521). A deletion spanning
// multiple runes or containing whitespace is treated as a word delete.
func (m *Model) recordVimDelete(deleted string) {
	if !m.vimApplyingFindEdit {
		m.clearVimFindChange()
	}
	m.vimHasLastDelete = true
	m.vimLastDeleteWord = utf8.RuneCountInString(deleted) > 1 || strings.ContainsAny(deleted, " \t")
	if m.vimLastDeleteCount < 1 {
		m.vimLastDeleteCount = 1
	}
	m.vimHasLastReplace = false
	m.vimLastReplaceText = nil
	m.vimHasLastPaste = false
	m.vimHasLastToggleCase = false
}

// recordVimPaste makes a completed paste the change `.` repeats.
func (m *Model) recordVimPaste() {
	m.vimHasLastPaste = true
	m.vimHasLastDelete = false
	m.vimLastDeleteWord = false
	m.vimHasLastReplace = false
	m.vimLastDeleteCount = 0
	m.vimLastReplaceText = nil
	m.vimHasLastToggleCase = false
	m.clearVimFindChange()
}

// applyVimDotRepeat replays the last completed Vim change (`.`): a find
// delete/change, a Replace-mode overwrite, a paste, or a delete, mirroring Rust
// vim_normal.repeat_last_change (#40521, #57564). When no complete edit is
// recorded the key is a no-op.
func (m *Model) applyVimDotRepeat(count int) bool {
	if m == nil {
		return false
	}
	if count > 0 {
		if !m.vimHasLastToggleCase {
			return false
		}
		// Rust's begin_vim_repeat validates the target before overriding the
		// recorded count. If there is no target under the cursor (for example
		// on an empty line), the repeat is a no-op and leaves last_change intact.
		if _, _, ok := m.vimCaseTarget(m.composer.Value(), m.vimValueByteOffset()); !ok {
			return false
		}
		m.vimLastToggleCaseCount = count
		m.toggleVimCase(count, false)
		return true
	}
	if count == 0 && m.vimHasLastEditorEdit {
		startedEdit := m.vimBeginEdit()
		op := m.vimLastEditorOp
		target := m.vimLastEditorTarget
		motion := m.vimLastEditorMotion
		editCount := m.vimLastEditorCount
		m.applyVimEdit(op, target, motion, editCount, "")
		if op == "c" && m.vimInsert {
			// A change operator opens insert mode; the recorder stays open so
			// the next insert session commits as part of the repeat.
			return true
		}
		m.vimFinishEdit(startedEdit)
		return true
	}
	if m.vimHasLastFindChange {
		startedEdit := m.vimBeginEdit()
		kind := m.vimLastFindKind
		forward := m.vimLastFindForward
		target := m.vimLastFindTarget
		operator := m.vimLastFindOperator
		insertText := append([]rune(nil), m.vimLastFindInsertText...)
		if !m.applyVimFindMotion(kind, forward, target, operator, false) {
			m.vimFinishEdit(startedEdit)
			return true
		}
		if operator == "c" {
			for _, ch := range insertText {
				m.composer.InsertString(string(ch))
			}
			m.vimInsert = false
		}
		m.vimFinishEdit(startedEdit)
		return true
	}
	if m.vimHasLastReplace && len(m.vimLastReplaceText) > 0 {
		startedEdit := m.vimBeginEdit()
		for _, ch := range m.vimLastReplaceText {
			m.replaceVimCharAdvancing(ch)
		}
		m.vimFinishEdit(startedEdit)
		return true
	}
	if m.vimHasLastPaste && m.vimYank != "" {
		// Like Vim, `.` repeats the paste with the current register.
		m.pasteVimAfterCursorWithRecord(false)
		return true
	}
	if m.vimHasLastToggleCase && m.vimLastToggleCaseCount > 0 {
		m.toggleVimCase(m.vimLastToggleCaseCount, false)
		return true
	}
	if !m.vimHasLastDelete {
		return false
	}
	deleteCount := m.vimLastDeleteCount
	if deleteCount < 1 {
		deleteCount = 1
	}
	startedEdit := m.vimBeginEdit()
	for i := 0; i < deleteCount; i++ {
		before := m.composer.Value()
		if m.vimLastDeleteWord {
			m.deleteVimWordAtCursor()
		} else {
			m.deleteVimCharAtCursor()
		}
		if m.composer.Value() == before {
			break
		}
	}
	m.vimFinishEdit(startedEdit)
	return true
}

// recordVimReplaceChange captures the final overwrite sequence for dot-repeat.
// Backspaces remove entries from the recovery stack, so only characters still
// present in the replace edit are replayed.
func (m *Model) recordVimReplaceChange() {
	if m == nil || len(m.vimReplaceRecovery) == 0 {
		return
	}
	text := make([]rune, 0, len(m.vimReplaceRecovery))
	for _, entry := range m.vimReplaceRecovery {
		if entry.absorbedPrefix {
			continue
		}
		text = append(text, entry.replacement)
	}
	if len(text) == 0 {
		return
	}
	m.vimHasLastDelete = false
	m.vimLastDeleteWord = false
	m.vimHasLastReplace = true
	m.vimLastDeleteCount = 0
	m.vimLastReplaceText = text
	m.vimHasLastPaste = false
	m.vimHasLastToggleCase = false
	m.clearVimFindChange()
}

// adjustVimPositionOutOfElements mirrors Rust's
// adjust_pos_out_of_elements(pos, prefer_start=false): a position inside an
// atomic composer element is snapped to the element's right edge.
func (m *Model) adjustVimPositionOutOfElements(pos int) int {
	if m == nil {
		return pos
	}
	for _, element := range m.composerElements {
		if pos > element.Start && pos < element.End {
			return element.End
		}
	}
	return pos
}

// isVimCommandTarget reports whether pos is outside every atomic element and
// on an extended-grapheme boundary, matching Rust is_vim_command_target.
func (m *Model) isVimCommandTarget(value string, pos int) bool {
	if m == nil || pos < 0 || pos > len(value) {
		return false
	}
	if pos < len(value) && !utf8.RuneStart(value[pos]) {
		return false
	}
	for _, element := range m.composerElements {
		if pos >= element.Start && pos < element.End {
			return false
		}
	}
	return vimIsGraphemeBoundary(value, pos)
}

// vimIsGraphemeBoundary reports whether offset is an extended grapheme boundary.
func vimIsGraphemeBoundary(text string, offset int) bool {
	if offset <= 0 || offset >= len(text) {
		return true
	}
	if !utf8.RuneStart(text[offset]) {
		return false
	}
	graphemes := uniseg.NewGraphemes(text[:offset])
	for graphemes.Next() {
		_, end := graphemes.Positions()
		if end == offset {
			return true
		}
		if end > offset {
			return false
		}
	}
	return offset == 0
}

// vimCaseTarget returns the first rune and end offset of the extended grapheme
// under the cursor, not crossing a line break and snapping out of elements.
func (m *Model) vimCaseTarget(value string, pos int) (rune, int, bool) {
	if pos < 0 || pos >= len(value) {
		return 0, 0, false
	}
	cellEnd := vimNextGraphemeBoundary(value, pos)
	end := m.adjustVimPositionOutOfElements(cellEnd)
	if strings.ContainsAny(value[pos:end], "\r\n") {
		return 0, 0, false
	}
	r, _ := utf8.DecodeRuneInString(value[pos:])
	if r == utf8.RuneError {
		return 0, 0, false
	}
	return r, end, true
}

// toggledVimCaseRune mirrors Rust's toggle_case match: one scalar, with explicit
// handling for full-uppercase expansions that the Unicode case tables keep as
// simple mappings in Go.
func toggledVimCaseRune(ch rune) rune {
	switch ch {
	case 'ß':
		return 'ẞ'
	case 'ᾳ':
		return 'ᾼ'
	case 'ῃ':
		return 'ῌ'
	case 'ῳ':
		return 'ῼ'
	}
	if (ch >= 0x1f80 && ch <= 0x1f87) || (ch >= 0x1f90 && ch <= 0x1f97) || (ch >= 0x1fa0 && ch <= 0x1fa7) {
		if converted := rune(ch + 8); converted != 0 {
			return converted
		}
	}
	upper := cases.Upper(language.Und).String(string(ch))
	if upperRunes := []rune(upper); len(upperRunes) == 1 && upperRunes[0] != ch {
		return upperRunes[0]
	}
	lower := cases.Lower(language.Und).String(string(ch))
	if lowerRunes := []rune(lower); len(lowerRunes) > 0 {
		return lowerRunes[0]
	}
	return ch
}

// toggleVimCase implements Normal-mode `~` with its count: toggle the first
// rune of each extended grapheme without crossing a line break, skip atomic
// elements, and keep exactly one undo step for every non-empty command even
// when only uncased characters were traversed.
func (m *Model) toggleVimCase(count int, record bool) bool {
	if m == nil || count < 1 {
		return false
	}
	startedEdit := m.vimBeginEdit()
	last := -1
	for i := 0; i < count; i++ {
		value := m.composer.Value()
		pos := m.vimValueByteOffset()
		ch, end, ok := m.vimCaseTarget(value, pos)
		if !ok {
			break
		}
		last = pos
		// Move past the target first so a replacement that changes byte length
		// keeps the cursor on the next grapheme.
		m.vimSetCursorAtByteOffset(end)
		if !m.isVimCommandTarget(value, pos) {
			continue
		}
		toggled := toggledVimCaseRune(ch)
		if toggled == ch {
			continue
		}
		chLen := utf8.RuneLen(ch)
		if chLen <= 0 || pos+chLen > len(value) {
			continue
		}
		replacement := string(toggled)
		next := value[:pos] + replacement + value[pos+chLen:]
		m.composer.SetValue(next)
		// The edit only touches the first rune of the grapheme, so surviving
		// elements after it shift by the byte delta; elements containing the
		// target are excluded by isVimCommandTarget and stay untouched.
		m.composerElements = transformComposerElements(m.composerElements, value, next)
		newEnd := end + len(replacement) - chLen
		m.vimSetCursorAtByteOffset(newEnd)
	}
	if last < 0 {
		m.vimFinishEdit(startedEdit)
		return false
	}
	m.editHistory.keepVimStep = true
	value := m.composer.Value()
	if _, _, ok := m.vimCaseTarget(value, m.vimValueByteOffset()); !ok {
		m.vimSetCursorAtByteOffset(last)
	}
	if record {
		m.clearVimFindChange()
		m.vimHasLastDelete = false
		m.vimLastDeleteWord = false
		m.vimHasLastReplace = false
		m.vimLastReplaceText = nil
		m.vimHasLastPaste = false
		m.vimHasLastToggleCase = true
		m.vimLastToggleCaseCount = count
	}
	m.vimFinishEdit(startedEdit)
	return true
}

// deleteVimWordAtCursor deletes the word under/after the cursor (the `dw` word
// motion), used to replay a recorded word delete.
func (m *Model) deleteVimWordAtCursor() {
	if m.vimLastDeleteCount < 1 {
		m.vimLastDeleteCount = 1
	}
	line := m.vimCurrentLine()
	col := m.vimCursorColumn()
	runes := []rune(line)
	from := runeIndexForByte(line, col)
	start := col
	end := byteOffsetForRuneIndex(line, vimNextWordStart(runes, from))
	value := m.composer.Value()
	startByte := m.vimLineStartByteOffset() + start
	endByte := m.vimLineStartByteOffset() + end
	if startByte < 0 || endByte > len(value) || startByte >= endByte {
		return
	}
	startedEdit := m.vimBeginEdit()
	wordCount := m.vimLastDeleteCount
	if wordCount < 1 {
		wordCount = 1
	}
	m.recordVimDelete(value[startByte:endByte])
	m.vimLastDeleteCount = wordCount
	m.vimCaptureRegister(value, startByte, endByte, value[startByte:endByte], false)
	next := value[:startByte] + value[endByte:]
	m.composer.SetValue(next)
	m.composerElements = transformComposerElements(m.composerElements, value, next)
	m.vimSetCursorAtByteOffset(startByte)
	m.vimFinishEdit(startedEdit)
}

// replaceVimCharAtCursor replaces the grapheme under the cursor with ch,
// staying in normal mode (Rust #39661 replace_char). Newline replacement
// moves the cursor to the start of the next line; any other character leaves
// the cursor on the replacement.
func (m *Model) replaceVimCharAtCursor(ch rune) {
	value := m.composer.Value()
	offset := m.vimValueByteOffset()
	if offset >= len(value) {
		return
	}
	startedEdit := m.vimBeginEdit()
	end := vimNextGraphemeBoundary(value, offset)
	replacement := string(ch)
	next := value[:offset] + replacement + value[end:]
	m.composer.SetValue(next)
	m.composerElements = transformComposerElements(m.composerElements, value, next)
	if ch == '\n' {
		m.vimSetCursorAtByteOffset(offset + len(replacement))
	} else {
		m.vimSetCursorAtByteOffset(offset)
	}
	m.vimFinishEdit(startedEdit)
}

// replaceVimCharAdvancing replaces the rune under the cursor and moves to the
// next character, or appends at the end of the draft (Vim replace mode, Rust
// #42194). A newline replacement moves the cursor into the following line.
func (m *Model) replaceVimCharAdvancing(ch rune) {
	if m == nil {
		return
	}
	value := m.composer.Value()
	offset := m.vimValueByteOffset()
	replacement := string(ch)
	if offset >= len(value) {
		m.replaceVimText(len(value), len(value), replacement)
		m.vimSetCursorAtByteOffset(len(value) + len(replacement))
		m.vimReplaceRecovery = append(m.vimReplaceRecovery, vimReplaceRecoveryEntry{
			replacement: ch,
			appended:    true,
		})
		return
	}
	original, size := utf8.DecodeRuneInString(value[offset:])
	m.replaceVimText(offset, offset+size, replacement)
	m.vimSetCursorAtByteOffset(offset + len(replacement))
	m.vimReplaceRecovery = append(m.vimReplaceRecovery, vimReplaceRecoveryEntry{
		replacement: ch,
		original:    original,
	})
}

func (m *Model) isVimReplaceMode() bool {
	return m != nil && m.vimReplaceMode
}

func (m *Model) absorbVimReplacePromptPrefix() {
	if m == nil || m.composerPrefix != composerPrefixNone || len(m.vimReplaceRecovery) == 0 {
		return
	}
	prefix, rest := splitComposerPrompt(m.composer.Value())
	if prefix == composerPrefixNone || m.composerCursorOffset() != prefix.len() {
		return
	}
	index := len(m.vimReplaceRecovery) - 1
	entry := &m.vimReplaceRecovery[index]
	if entry.replacement != []rune(prefix.text())[0] {
		return
	}
	entry.absorbedPrefix = true
	m.composerPrefix = prefix
	before := m.composer.Value()
	m.composer.SetValue(rest)
	m.composerElements = transformComposerElements(m.composerElements, before, rest)
	m.setComposerCursorOffset(0)
	m.refreshComposerPrompt()
}

func (m *Model) backspaceVimReplacePromptPrefix() bool {
	if m == nil || m.composerPrefix == composerPrefixNone || m.composerCursorOffset() != 0 {
		return false
	}
	if len(m.vimReplaceRecovery) > 0 {
		index := len(m.vimReplaceRecovery) - 1
		entry := m.vimReplaceRecovery[index]
		if entry.absorbedPrefix && entry.replacement == []rune(m.composerPrefix.text())[0] {
			m.vimReplaceRecovery = m.vimReplaceRecovery[:index]
			if !entry.appended && entry.original != 0 {
				before := m.composer.Value()
				after := string(entry.original) + before
				m.composer.SetValue(after)
				m.composerElements = transformComposerElements(m.composerElements, before, after)
			}
		}
	}
	m.clearComposerPrefix()
	m.refreshSlashPopup()
	return true
}

func (m *Model) clearVimReplaceRecovery() {
	if m != nil {
		m.vimReplaceRecovery = nil
	}
}

// replaceVimText replaces a byte range with text. Callers own cursor placement
// and the surrounding edit transaction.
func (m *Model) replaceVimText(start, end int, text string) {
	if m == nil {
		return
	}
	value := m.composer.Value()
	if start < 0 || end < start || end > len(value) {
		return
	}
	after := value[:start] + text + value[end:]
	m.composer.SetValue(after)
	m.composerElements = transformComposerElements(m.composerElements, value, after)
}

// restoreVimReplacedCharacter implements replace-mode Backspace recovery: the
// most recent overwritten rune is restored, or the most recent appended rune
// is removed. With no recovery entry it falls back to ordinary cursor motion.
func (m *Model) restoreVimReplacedCharacter() {
	if m == nil || len(m.vimReplaceRecovery) == 0 {
		m.vimCursorLeft()
		return
	}
	entry := m.vimReplaceRecovery[len(m.vimReplaceRecovery)-1]
	m.vimReplaceRecovery = m.vimReplaceRecovery[:len(m.vimReplaceRecovery)-1]
	value := m.composer.Value()
	offset := m.vimValueByteOffset()
	replacement := string(entry.replacement)
	start := offset - len(replacement)
	if start < 0 || start > len(value) || !strings.HasPrefix(value[start:], replacement) {
		m.vimCursorLeft()
		return
	}
	if entry.appended {
		value = value[:start] + value[start+len(replacement):]
	} else {
		value = value[:start] + string(entry.original) + value[start+len(replacement):]
	}
	before := m.composer.Value()
	m.composer.SetValue(value)
	m.composerElements = transformComposerElements(m.composerElements, before, value)
	m.vimSetCursorAtByteOffset(start)
}

// deleteVimToLineEnd removes the text from the cursor to the end of the
// current line, keeping the newline (D / C).
func (m *Model) deleteVimToLineEnd() {
	value := m.composer.Value()
	offset := m.vimValueByteOffset()
	line := m.vimCurrentLine()
	col := m.vimCursorColumn()
	if col >= len(line) {
		return
	}
	startedEdit := m.vimBeginEdit()
	end := offset + len(line) - col
	m.vimCaptureRegister(value, offset, end, value[offset:end], false)
	next := value[:offset] + value[end:]
	m.composer.SetValue(next)
	m.composerElements = transformComposerElements(m.composerElements, value, next)
	m.vimSetCursorAtByteOffset(offset)
	m.vimFinishEdit(startedEdit)
}

// deleteVimLine removes the whole current line including its newline (dd).
func (m *Model) deleteVimLine() {
	value := m.composer.Value()
	lines := strings.Split(value, "\n")
	row := m.composer.Line()
	if row < 0 || row >= len(lines) {
		return
	}
	startedEdit := m.vimBeginEdit()
	offset := 0
	for i := 0; i < row; i++ {
		offset += len(lines[i]) + 1
	}
	end := offset + len(lines[row])
	if row < len(lines)-1 {
		end++
	}
	m.vimCaptureRegister(value, offset, end, lines[row], true)
	next := value[:offset] + value[end:]
	m.composer.SetValue(next)
	m.composerElements = transformComposerElements(m.composerElements, value, next)
	m.vimSetCursorAtByteOffset(offset)
	m.vimFinishEdit(startedEdit)
}

// yankVimLine stores the current line in the Vim yank buffer (Y / yy).
func (m *Model) yankVimLine() {
	value := m.composer.Value()
	start := m.vimLineStartByteOffset()
	m.vimCaptureRegister(value, start, start+len(m.vimCurrentLine()), m.vimCurrentLine(), true)
}

// yankVimLines mirrors Rust yank_vim_lines(count): linewise yank of the current
// line and the requested number of following lines, including trailing newlines.
func (m *Model) yankVimLines(count int) {
	value := m.composer.Value()
	start, end := m.vimCountedLines(value, m.vimValueByteOffset(), count)
	m.vimSetLinewiseRegister(value, start, end)
}

// pasteVimAfterCursor inserts the yank buffer after the cursor (p). Linewise
// yanks paste on the following line, matching Vim and Rust #44742.
func (m *Model) pasteVimAfterCursor() {
	m.pasteVimAfterCursorWithRecord(true)
}

// pasteVimAfterCursorWithRecord performs the paste and, when record is set,
// stores the register generation for dot-repeat. Dot replay passes false so a
// repeated paste does not rewrite the recorded change.
func (m *Model) pasteVimAfterCursorWithRecord(record bool) {
	if m.vimYank == "" {
		return
	}
	startedEdit := m.vimBeginEdit()
	value := m.composer.Value()
	if m.vimYankLinewise {
		offset := m.vimValueByteOffset()
		eol := vimEndOfLine(value, offset)
		insertAt := eol
		cursor := eol
		text := m.vimYank
		if len(value) == 0 {
			text = strings.TrimSuffix(text, "\n")
			cursor = 0
		} else if eol < len(value) {
			insertAt = eol + 1
			cursor = insertAt
			if !strings.HasSuffix(text, "\n") {
				text += "\n"
			}
		} else {
			text = "\n" + strings.TrimSuffix(text, "\n")
			cursor = insertAt + 1
		}
		spans := m.vimRegisterSpans(m.vimYank)
		if strings.HasPrefix(text, "\n") && !strings.HasPrefix(m.vimYank, "\n") {
			shifted := make([]composerRegisterSpan, len(spans))
			copy(shifted, spans)
			for i := range shifted {
				shifted[i].Start++
				shifted[i].End++
			}
			spans = shifted
		}
		m.insertComposerRegisterText(text, spans, insertAt, "", "")
		value = m.composer.Value()
		m.vimSetCursorAtByteOffset(cursor)
		if record {
			m.recordVimPaste()
		}
		m.vimFinishEdit(startedEdit)
		return
	}
	offset := m.vimNextAtomic(value, m.vimValueByteOffset())
	m.vimSetCursorAtByteOffset(offset)
	m.insertComposerRegisterText(m.vimYank, m.vimRegisterSpans(m.vimYank), offset, "", "")
	if record {
		m.recordVimPaste()
	}
	m.vimFinishEdit(startedEdit)
}

// pasteVimBeforeCursor inserts the yank buffer before the cursor (P). A
// linewise yank pastes above the current line.
func (m *Model) pasteVimBeforeCursor() {
	if m == nil || m.vimYank == "" {
		return
	}
	startedEdit := m.vimBeginEdit()
	if m.vimYankLinewise {
		lineStart := m.vimLineStartByteOffset()
		text := strings.TrimRight(m.vimYank, "\n")
		_, contentStart := m.insertComposerRegisterText(text, m.vimRegisterSpans(text), lineStart, "", "\n")
		m.vimSetCursorAtByteOffset(contentStart)
		m.recordVimPaste()
		m.vimFinishEdit(startedEdit)
		return
	}
	offset := m.vimValueByteOffset()
	m.insertComposerRegisterText(m.vimYank, m.vimRegisterSpans(m.vimYank), offset, "", "")
	m.recordVimPaste()
	m.vimFinishEdit(startedEdit)
}

// deleteVimCharBeforeCursor removes the grapheme before the cursor (X). At the
// start of a line Vim leaves the line break alone.
func (m *Model) deleteVimCharBeforeCursor() {
	if m == nil {
		return
	}
	offset := m.vimValueByteOffset()
	lineStart := m.vimLineStartByteOffset()
	if offset <= lineStart || offset > len(m.composer.Value()) {
		return
	}
	_, size := utf8.DecodeLastRuneInString(m.composer.Value()[:offset])
	startedEdit := m.vimBeginEdit()
	m.replaceVimText(offset-size, offset, "")
	m.vimSetCursorAtByteOffset(offset - size)
	m.vimFinishEdit(startedEdit)
}

// deleteVimCharBeforeCursorCount mirrors Counted X / dh: remove count atomic
// graphemes before the cursor without crossing the current line start.
func (m *Model) deleteVimCharBeforeCursorCount(count int) {
	if m == nil {
		return
	}
	if count < 1 {
		count = 1
	}
	value := m.composer.Value()
	origin := m.vimValueByteOffset()
	lineStart := vimBeginningOfLine(value, origin)
	if origin <= lineStart || origin > len(value) {
		return
	}
	target := origin
	for i := 0; i < count; i++ {
		target = m.vimPrevAtomic(value, target)
		if target <= lineStart {
			target = lineStart
			break
		}
	}
	if target >= origin {
		return
	}
	startedEdit := m.vimBeginEdit()
	m.vimCaptureRegister(value, target, origin, value[target:origin], false)
	m.vimReplaceRangeRaw(target, origin, "")
	m.vimSetCursorAtByteOffset(target)
	m.vimFinishEdit(true)
	m.vimRecordSemanticEdit("d", "backward_char", vimMotionLeft, count, "")
	_ = startedEdit
}

// substituteVimLine replaces the current line with an empty one and enters
// insert mode (S).
func (m *Model) substituteVimLine() {
	if m == nil {
		return
	}
	startedEdit := m.vimBeginEdit()
	lineStart := m.vimLineStartByteOffset()
	lineEnd := lineStart + len(m.vimCurrentLine())
	m.replaceVimText(lineStart, lineEnd, "")
	m.vimSetCursorAtByteOffset(lineStart)
	m.vimInsert = true
	m.vimFinishEdit(startedEdit)
}

// vimCaptureRegister stores text as the Vim register together with the
// structured elements and local images inside value[start:end) (Rust #57564).
func (m *Model) vimCaptureRegister(value string, start int, end int, text string, linewise bool) {
	m.storeComposerRegister(text, linewise, m.vimElementsWithin(start, end), m.killBufferImagesWithin(start, end))
}

// vimRegisterSpans resolves the live register payloads for the given register
// text.
func (m *Model) vimRegisterSpans(text string) []composerRegisterSpan {
	if m == nil {
		return nil
	}
	return composerRegisterSpans(text, m.vimRegisterElements, m.composerKillBufferImages)
}

// vimElementsWithin returns the composer elements fully inside [start, end)
// with ranges relative to start.
func (m *Model) vimElementsWithin(start int, end int) []ComposerTextElement {
	if m == nil || len(m.composerElements) == 0 {
		return nil
	}
	var elements []ComposerTextElement
	for _, element := range m.composerElements {
		if element.Start < start || element.End > end || element.Start >= element.End {
			continue
		}
		elements = append(elements, ComposerTextElement{
			Start:       element.Start - start,
			End:         element.End - start,
			Placeholder: element.Placeholder,
		})
	}
	sort.Slice(elements, func(i int, j int) bool { return elements[i].Start < elements[j].Start })
	return elements
}

// vimWordMotion moves the cursor by word boundaries on the current line.
// kind 1 = w (next word start), -1 = b (previous word start), 2 = e (end of
// current or next word). A word is a run of non-space runes (an approximation
// of Vim's word for the composer surface).
func (m *Model) vimWordMotion(kind int) {
	line := m.vimCurrentLine()
	runes := []rune(line)
	byteCol := m.vimCursorColumn()
	from := runeIndexForByte(line, byteCol)
	if from > len(runes) {
		from = len(runes)
	}
	var target int
	switch kind {
	case 1:
		target = vimNextWordStart(runes, from)
	case -1:
		target = vimPrevWordStart(runes, from)
	default:
		target = vimWordEndIndex(runes, from)
	}
	if target < 0 {
		target = 0
	}
	if target > len(runes) {
		target = len(runes)
	}
	m.composer.SetCursorColumn(byteOffsetForRuneIndex(line, target))
}

// startVimFind begins a find/till motion that waits for the next typed
// character as its target. kind 0 = find (land on the target), 1 = till (stop
// just before/after); forward selects f/t vs F/T; operator carries a pending
// d/y/c when f/t is used as an operator motion.
func (m *Model) startVimFind(kind int, forward bool, operator string) {
	m.vimPendingFind = true
	m.vimFindKind = kind
	m.vimFindForward = forward
	m.vimFindOperator = operator
}

func (m *Model) clearVimFind() {
	m.vimPendingFind = false
	m.vimFindKind = 0
	m.vimFindForward = false
	m.vimFindOperator = ""
}

// startVimSearch begins a Vim composer search (Rust #41586 vim_search.rs):
// typed runes become the query until Enter executes it or Esc cancels it.
// When operator is non-empty (d / y / c pressed before the search), the
// accepted search applies that operator over the cursor->match range instead
// of being a plain motion.
func (m *Model) startVimSearch(forward bool, operator string) {
	m.vimSearchMode = true
	m.vimSearchForward = forward
	m.vimSearchQuery = ""
	m.vimSearchMatches = nil
	m.vimSearchIndex = -1
	m.vimSearchOp = operator
	m.vimPendingOp = ""
	m.vimPendingObject = ""
}

// cancelVimSearch abandons the active search query and clears its state.
func (m *Model) cancelVimSearch() {
	m.vimSearchMode = false
	m.vimSearchQuery = ""
	m.vimSearchMatches = nil
	m.vimSearchIndex = -1
	m.vimSearchOp = ""
}

// renderVimSearchFooter returns the live Vim search query footer (Rust #41586
// bottom_pane/textarea/vim_search.rs SearchInput): the direction sigil followed
// by the query being entered.
func (m *Model) renderVimSearchFooter() string {
	prefix := "/"
	if !m.vimSearchForward {
		prefix = "?"
	}
	return m.footerStyle.Render(prefix + m.vimSearchQuery)
}

// executeVimSearch finds matches for the entered query and lands on the first
// match relative to the cursor. When a pending d/y/c operator was carried into
// the search, it applies that operator over the cursor->match range instead.
func (m *Model) executeVimSearch() {
	query := m.vimSearchQuery
	forward := m.vimSearchForward
	operator := m.vimSearchOp
	m.vimSearchMode = false
	m.vimSearchOp = ""
	m.vimSearchQuery = query
	if query == "" {
		m.vimSearchMatches = nil
		m.vimSearchIndex = -1
		return
	}
	m.vimSearchMatches = findVimSearchMatches(m.composer.Value(), query)
	if len(m.vimSearchMatches) == 0 {
		m.vimSearchIndex = -1
		return
	}
	m.vimSearchIndex = m.firstVimSearchIndexFrom(m.vimValueByteOffset(), forward)
	if operator != "" {
		m.applyVimSearchOperator(operator, m.vimSearchMatches[m.vimSearchIndex].Start)
		return
	}
	m.applyVimSearchMatch()
}

// jumpVimSearchMatch moves to the next (or previous) search match, wrapping.
func (m *Model) jumpVimSearchMatch(next bool) {
	operator := m.vimSearchOp
	if operator == "" {
		operator = m.vimPendingOp
	}
	if len(m.vimSearchMatches) == 0 {
		if m.vimSearchQuery == "" {
			return
		}
		m.vimSearchMatches = findVimSearchMatches(m.composer.Value(), m.vimSearchQuery)
		m.vimSearchIndex = m.firstVimSearchIndexFrom(m.vimValueByteOffset(), m.vimSearchForward)
		if len(m.vimSearchMatches) == 0 {
			return
		}
	}
	if next {
		m.vimSearchIndex++
		if m.vimSearchIndex >= len(m.vimSearchMatches) {
			m.vimSearchIndex = 0
		}
	} else {
		m.vimSearchIndex--
		if m.vimSearchIndex < 0 {
			m.vimSearchIndex = len(m.vimSearchMatches) - 1
		}
	}
	if operator != "" {
		m.vimSearchOp = ""
		m.vimPendingOp = ""
		m.applyVimSearchOperator(operator, m.vimSearchMatches[m.vimSearchIndex].Start)
		return
	}
	m.applyVimSearchMatch()
}

// applyVimSearchOperator applies a pending d/y/c operator to the byte range
// spanning the cursor and the target search match (Rust #41586
// bottom_pane/textarea/vim_search.rs apply_vim_search operator transaction).
func (m *Model) applyVimSearchOperator(operator string, target int) {
	origin := m.vimValueByteOffset()
	if origin == target {
		return
	}
	start, end := origin, target
	if start > end {
		start, end = end, start
	}
	value := m.composer.Value()
	valueLen := len(value)
	if start < 0 {
		start = 0
	}
	if end > valueLen {
		end = valueLen
	}
	// A motion end at column zero may be treated as linewise when the spanned
	// text up to the line start is blank; an exclusive line-start end is
	// otherwise retracted by one byte.
	if start <= valueLen {
		lineStart := vimLineStartByteOffsetFor(value, start)
		if lineStart > start {
			lineStart = start
		}
		_, colEnd := vimLineColumnForByteOffset(value, end)
		endsAtLineStart := colEnd == 0 && end <= valueLen
		linewise := endsAtLineStart && strings.TrimSpace(value[lineStart:start]) == ""
		if linewise {
			start = lineStart
		} else if endsAtLineStart && end > 0 {
			end--
		}
	}
	m.vimPendingOp = operator
	if operator == "y" {
		m.vimSearchMoveCursor(start)
	}
	m.applyVimOperatorValueRange(start, end)
}

// applyVimSearchMatch moves the composer cursor to the current search match.
func (m *Model) applyVimSearchMatch() {
	if m.vimSearchIndex < 0 || m.vimSearchIndex >= len(m.vimSearchMatches) {
		return
	}
	m.vimSearchMoveCursor(m.vimSearchMatches[m.vimSearchIndex].Start)
}

// vimSearchMoveCursor positions the composer cursor at a byte offset within the
// value, moving to the containing logical line first.
func (m *Model) vimSearchMoveCursor(offset int) {
	row, col := vimLineColumnForByteOffset(m.composer.Value(), offset)
	for m.composer.Line() < row {
		m.composer.CursorDown()
	}
	for m.composer.Line() > row {
		m.composer.CursorUp()
	}
	m.composer.SetCursorColumn(col)
}

func vimLineColumnForByteOffset(value string, offset int) (row int, col int) {
	lines := strings.Split(value, "\n")
	remaining := offset
	for i, line := range lines {
		if remaining <= len(line) {
			return i, remaining
		}
		remaining -= len(line) + 1
	}
	if len(lines) == 0 {
		return 0, 0
	}
	return len(lines) - 1, len(lines[len(lines)-1])
}

// vimLineStartByteOffsetFor returns the byte offset of the start of the logical
// line containing offset within value.
func vimLineStartByteOffsetFor(value string, offset int) int {
	if offset <= 0 {
		return 0
	}
	lines := strings.Split(value, "\n")
	remaining := offset
	start := 0
	for i, line := range lines {
		if remaining <= len(line) {
			return start
		}
		remaining -= len(line) + 1
		start += len(line) + 1
		if i == len(lines)-1 {
			return start
		}
	}
	return start
}

// firstVimSearchIndexFrom returns the match index nearest the cursor in the
// given direction, wrapping to the other end when no match lies beyond it.
func (m *Model) firstVimSearchIndexFrom(cursor int, forward bool) int {
	if len(m.vimSearchMatches) == 0 {
		return -1
	}
	if forward {
		for i, match := range m.vimSearchMatches {
			if match.Start >= cursor {
				return i
			}
		}
		return 0
	}
	for i := len(m.vimSearchMatches) - 1; i >= 0; i-- {
		if m.vimSearchMatches[i].Start < cursor {
			return i
		}
	}
	return len(m.vimSearchMatches) - 1
}

// findVimSearchMatches returns the byte-offset ranges of case-insensitive
// substring matches of query within text, mapping folded (lowercased) byte
// ranges back to original Unicode byte ranges.
func findVimSearchMatches(text, query string) []vimSearchRange {
	if text == "" || query == "" {
		return nil
	}
	queryLower := strings.ToLower(query)
	if queryLower == "" {
		return nil
	}
	type foldedSpan struct {
		foldedStart  int
		foldedEnd    int
		originalFrom int
		originalTo   int
	}
	folded := strings.Builder{}
	spans := []foldedSpan{}
	for originalFrom, r := range text {
		originalTo := originalFrom + utf8.RuneLen(r)
		lower := unicode.ToLower(r)
		foldedStart := folded.Len()
		folded.WriteRune(lower)
		spans = append(spans, foldedSpan{foldedStart: foldedStart, foldedEnd: folded.Len(), originalFrom: originalFrom, originalTo: originalTo})
	}
	foldedText := folded.String()
	ranges := []vimSearchRange{}
	searchFrom := 0
	for searchFrom <= len(foldedText) {
		relativeStart := strings.Index(foldedText[searchFrom:], queryLower)
		if relativeStart < 0 {
			break
		}
		foldedStart := searchFrom + relativeStart
		foldedEnd := foldedStart + len(queryLower)
		originalFrom := -1
		originalTo := 0
		for _, span := range spans {
			if span.foldedEnd <= foldedStart || span.foldedStart >= foldedEnd {
				continue
			}
			if originalFrom < 0 {
				originalFrom = span.originalFrom
			}
			originalTo = span.originalTo
		}
		if originalFrom >= 0 {
			ranges = append(ranges, vimSearchRange{Start: originalFrom, End: originalTo})
		}
		searchFrom = foldedEnd
	}
	return ranges
}

// resolveVimFind applies a find/till motion to the current line using the
// captured kind/direction/operator. When a pending operator is present the
// motion applies it over the resulting character range; otherwise the cursor
// moves to the destination (mirrors Rust find_vim_character).
func (m *Model) resolveVimFind(target rune) {
	kind := m.vimFindKind
	forward := m.vimFindForward
	operator := m.vimFindOperator
	m.clearVimFind()
	m.applyVimFindMotion(kind, forward, target, operator, true)
}

// applyVimFindMotion performs one line-local find/till motion. A non-empty
// operator applies that operator over the Rust-compatible character range;
// otherwise the cursor moves to the destination. record stores a delete or
// change for semantic `.` replay.
func (m *Model) applyVimFindMotion(kind int, forward bool, target rune, operator string, record bool) bool {
	line := m.vimCurrentLine()
	col := byteOffsetForRuneIndex(line, m.vimCursorColumn())
	foundStart, foundEnd, ok := vimFindGraphemeRange(line, col, target, kind, forward)
	if !ok {
		if operator != "" {
			m.cancelVimOperator()
		}
		return false
	}
	if operator == "" {
		destination := foundStart
		if kind == 1 && forward {
			destination = vimPreviousGraphemeStart(line, foundStart, col)
		} else if kind == 1 {
			destination = foundEnd
		}
		m.composer.SetCursorColumn(runeIndexForByte(line, destination))
		return true
	}
	var start, end int
	switch {
	case forward && kind == 0: // f: cursor..target end
		start, end = col, foundEnd
	case !forward && kind == 0: // F: target start..cursor
		start, end = foundStart, col
	case forward && kind == 1: // t: cursor..target start
		start, end = col, foundStart
	default: // T: target end..cursor
		start, end = foundEnd, col
	}
	if operator == "y" {
		m.vimSetCursorAtByteOffset(m.vimLineStartByteOffset() + start)
	}
	m.vimPendingOp = operator
	m.vimApplyingFindEdit = true
	m.applyVimOperatorRange(start, end)
	m.vimApplyingFindEdit = false
	if record && (operator == "d" || operator == "c") {
		m.recordVimFindChange(operator, kind, forward, target)
	}
	return true
}

// recordVimFindChange stores a completed find delete/change for `.` replay.
func (m *Model) recordVimFindChange(operator string, kind int, forward bool, target rune) {
	m.vimHasLastFindChange = true
	m.vimLastFindKind = kind
	m.vimLastFindForward = forward
	m.vimLastFindTarget = target
	m.vimLastFindOperator = operator
	m.vimLastFindInsertText = nil
	m.vimFindChangeRecording = operator == "c"
	m.vimHasLastDelete = false
	m.vimLastDeleteWord = false
	m.vimHasLastReplace = false
	m.vimLastReplaceText = nil
	m.vimHasLastPaste = false
	m.vimHasLastToggleCase = false
}

func (m *Model) clearVimFindChange() {
	if m == nil {
		return
	}
	m.vimHasLastFindChange = false
	m.vimLastFindKind = 0
	m.vimLastFindForward = false
	m.vimLastFindTarget = 0
	m.vimLastFindOperator = ""
	m.vimLastFindInsertText = nil
	m.vimFindChangeRecording = false
}

type vimGraphemeRange struct {
	start int
	end   int
	text  string
}

func vimLineGraphemes(line string) []vimGraphemeRange {
	graphemes := uniseg.NewGraphemes(line)
	ranges := make([]vimGraphemeRange, 0, len(line))
	for graphemes.Next() {
		start, end := graphemes.Positions()
		ranges = append(ranges, vimGraphemeRange{start: start, end: end, text: graphemes.Str()})
	}
	return ranges
}

func vimNextGraphemeBoundary(text string, offset int) int {
	if offset >= len(text) {
		return len(text)
	}
	graphemes := uniseg.NewGraphemes(text[offset:])
	if graphemes.Next() {
		_, end := graphemes.Positions()
		return offset + end
	}
	return len(text)
}

func vimPreviousGraphemeStart(line string, before, fallback int) int {
	graphemes := vimLineGraphemes(line)
	for i := len(graphemes) - 1; i >= 0; i-- {
		if graphemes[i].start < before {
			return graphemes[i].start
		}
	}
	return fallback
}

// vimFindGraphemeRange returns the byte range of the matching extended
// grapheme for a line-local f/F/t/T motion. A target matches when it is the
// first rune of the grapheme, mirroring Rust's grapheme.starts_with(target).
func vimFindGraphemeRange(line string, from int, target rune, kind int, forward bool) (int, int, bool) {
	graphemes := vimLineGraphemes(line)
	targetText := string(target)
	if forward {
		for _, grapheme := range graphemes {
			if grapheme.start > from && strings.HasPrefix(grapheme.text, targetText) {
				return grapheme.start, grapheme.end, true
			}
		}
		return 0, 0, false
	}
	for i := len(graphemes) - 1; i >= 0; i-- {
		grapheme := graphemes[i]
		if grapheme.end <= from && strings.HasPrefix(grapheme.text, targetText) {
			return grapheme.start, grapheme.end, true
		}
	}
	return 0, 0, false
}

func runeIndexForByte(s string, byteCol int) int {
	if byteCol <= 0 {
		return 0
	}
	bytePos, runeCount := 0, 0
	for bytePos < len(s) && bytePos < byteCol {
		_, size := utf8.DecodeRuneInString(s[bytePos:])
		if size <= 0 {
			break
		}
		bytePos += size
		runeCount++
	}
	return runeCount
}

func byteOffsetForRuneIndex(s string, runeIndex int) int {
	if runeIndex <= 0 {
		return 0
	}
	bytePos, runeCount := 0, 0
	for bytePos < len(s) && runeCount < runeIndex {
		_, size := utf8.DecodeRuneInString(s[bytePos:])
		if size <= 0 {
			break
		}
		bytePos += size
		runeCount++
	}
	return bytePos
}

func isVimSpace(r rune) bool {
	return unicode.IsSpace(r)
}

func vimNextWordStart(runes []rune, from int) int {
	i := from
	if i < len(runes) && !isVimSpace(runes[i]) {
		// Move to the end of the current word.
		for i < len(runes) && !isVimSpace(runes[i]) {
			i++
		}
	}
	// Skip spaces to the next word start.
	for i < len(runes) && isVimSpace(runes[i]) {
		i++
	}
	return i
}

// vimLineStartByteOffset returns the byte offset of the current line's start
// within the composer value.
func (m *Model) vimLineStartByteOffset() int {
	lines := strings.Split(m.composer.Value(), "\n")
	offset := 0
	for i := 0; i < m.composer.Line() && i < len(lines); i++ {
		offset += len(lines[i]) + 1
	}
	return offset
}

// vimSetCursorAtByteOffset positions the textarea cursor at an absolute byte
// offset of the composer value. SetValue leaves the cursor on the last row, so
// the target row is reached by navigating up and the column set within it -
// matching Rust's cursor position after edits (the cursor stays at the edit
// point).
func (m *Model) vimSetCursorAtByteOffset(offset int) {
	value := m.composer.Value()
	if offset < 0 {
		offset = 0
	}
	if offset > len(value) {
		offset = len(value)
	}
	prefix := value[:offset]
	row := strings.Count(prefix, "\n")
	currentRow := m.composer.Line()
	for currentRow > row {
		m.composer.CursorUp()
		currentRow--
	}
	for currentRow < row {
		m.composer.CursorDown()
		currentRow++
	}
	colByte := offset
	if nl := strings.LastIndex(prefix, "\n"); nl >= 0 {
		colByte = offset - nl - 1
	}
	lines := strings.Split(value, "\n")
	col := colByte
	if row >= 0 && row < len(lines) {
		col = runeIndexForByte(lines[row], colByte)
	}
	m.composer.SetCursorColumn(col)
}

// applyVimLineOperatorRepeat handles dd / yy / cc from the pending operator,
// combining the count typed before and after the operator as Rust does.
func (m *Model) applyVimLineOperatorRepeat() {
	op := m.vimPendingOp
	count := m.vimCountValue()
	m.vimPendingOp = ""
	m.vimPendingObject = ""
	m.vimOperatorCount = 0
	m.clearVimCount()
	startedEdit := m.vimBeginEdit()
	changed := m.applyVimEdit(op, "line", 0, count, "")
	if op == "c" {
		// Leave the transaction open for the insert session, matching applyVimEdit
		// callers elsewhere. A no-op change (empty buffer) still commits cleanly.
		if !m.vimInsert {
			m.vimFinishEdit(startedEdit && changed)
		}
		return
	}
	m.vimFinishEdit(startedEdit && changed)
}

// vimOperatorMotion applies a pending operator to a motion. The operator count
// is already stored in vimCountOperator; digits typed after the operator live
// in vimCountDigits, and VimCounts::value multiplies them.
func (m *Model) vimOperatorMotion(keySpec string) bool {
	switch {
	case m.keyMatches("vim_operator", "motion_find_forward", keySpec):
		m.startVimFind(0, true, m.vimPendingOp)
		return true
	case m.keyMatches("vim_operator", "motion_find_backward", keySpec):
		m.startVimFind(0, false, m.vimPendingOp)
		return true
	case m.keyMatches("vim_operator", "motion_till_forward", keySpec):
		m.startVimFind(1, true, m.vimPendingOp)
		return true
	case m.keyMatches("vim_operator", "motion_till_backward", keySpec):
		m.startVimFind(1, false, m.vimPendingOp)
		return true
	}
	motion := vimMotion(-1)
	switch {
	case m.keyMatches("vim_operator", "motion_left", keySpec):
		motion = vimMotionLeft
	case m.keyMatches("vim_operator", "motion_right", keySpec):
		motion = vimMotionRight
	case m.keyMatches("vim_operator", "motion_up", keySpec):
		motion = vimMotionUp
	case m.keyMatches("vim_operator", "motion_down", keySpec):
		motion = vimMotionDown
	case m.keyMatches("vim_operator", "motion_word_forward", keySpec):
		motion = vimMotionWordForward
	case m.keyMatches("vim_operator", "motion_word_backward", keySpec):
		motion = vimMotionWordBackward
	case m.keyMatches("vim_operator", "motion_word_end", keySpec):
		motion = vimMotionWordEnd
	case m.keyMatches("vim_operator", "motion_line_start", keySpec):
		motion = vimMotionLineStart
	case m.keyMatches("vim_operator", "motion_line_end", keySpec):
		motion = vimMotionLineEnd
	}
	if motion < 0 {
		return false
	}
	op := m.vimPendingOp
	count := m.vimCountValue()
	m.vimPendingOp = ""
	m.vimPendingObject = ""
	m.vimOperatorCount = 0
	m.clearVimCount()
	startedEdit := m.vimBeginEdit()
	changed := m.applyVimEdit(op, "motion", motion, count, "")
	if op == "c" {
		if !m.vimInsert {
			m.vimFinishEdit(startedEdit && changed)
		}
		return true
	}
	m.vimFinishEdit(startedEdit && changed)
	return true
}

// vimNextWordStartCount advances the word-forward motion count times.
func vimNextWordStartCount(runes []rune, from int, count int) int {
	pos := from
	for i := 0; i < count; i++ {
		next := vimNextWordStart(runes, pos)
		if next == pos {
			break
		}
		pos = next
	}
	return pos
}

// vimPrevWordStartCount advances the word-backward motion count times.
func vimPrevWordStartCount(runes []rune, from int, count int) int {
	pos := from
	for i := 0; i < count; i++ {
		next := vimPrevWordStart(runes, pos)
		if next == pos {
			break
		}
		pos = next
	}
	return pos
}

// applyVimOperatorTextObject applies a pending operator to a text object
// selected after i / a (inner / around) or directly for parens. Returns false
// when keySpec is not a valid text-object key for the current selection mode.
func (m *Model) applyVimOperatorTextObject(keySpec string) bool {
	value := m.composer.Value()
	lineStart := m.vimBeginningOfCurrentLine(value)
	lineEnd := m.vimEndOfCurrentLine(value)
	line := value[lineStart:lineEnd]
	col := m.vimValueByteOffset() - lineStart
	runes := []rune(line)
	from := runeIndexForByte(line, col)
	var start, end int
	switch {
	case keySpec == "w" || keySpec == "shift-w":
		wordStart := vimWordStartIndex(runes, from)
		wordEnd := vimWordEndIndex(runes, from) + 1
		if wordEnd > len(runes) {
			wordEnd = len(runes)
		}
		start = byteOffsetForRuneIndex(line, wordStart)
		end = byteOffsetForRuneIndex(line, wordEnd)
		if m.vimPendingObject == "around" {
			start = vimWordAroundStart(line, start)
			end = vimWordAroundEnd(line, end)
		}
	case keySpec == "(" || keySpec == "shift-(" || keySpec == ")" || keySpec == "shift-)" || keySpec == "b":
		parenStart, parenEnd, ok := vimEnclosingParens(line, col)
		if !ok {
			m.cancelVimOperator()
			return true
		}
		if m.vimPendingObject == "around" {
			start, end = parenStart, parenEnd+1
		} else {
			start, end = parenStart+1, parenEnd
		}
	default:
		return false
	}
	op := m.vimPendingOp
	m.vimPendingOp = ""
	m.vimPendingObject = ""
	start += lineStart
	end += lineStart
	startedEdit := m.vimBeginEdit()
	changed := m.vimApplyOperatorToRange(op, start, end)
	if op == "c" {
		m.vimInsert = true
		return true
	}
	m.vimFinishEdit(startedEdit && changed)
	return true
}

func (m *Model) cancelVimOperator() {
	m.vimPendingOp = ""
	m.vimPendingObject = ""
	m.vimOperatorCount = 0
	m.clearVimCount()
}

// vimLineStartOffset returns the byte offset of line row's start in the
// composer value.
func (m *Model) vimLineStartOffset(row int, lines []string) int {
	start := 0
	for i := 0; i < row && i < len(lines); i++ {
		start += len(lines[i]) + 1
	}
	return start
}

// vimLineEndInclusive returns the byte offset just after line row, including
// its trailing newline when present (or the value end for the last line).
func (m *Model) vimLineEndInclusive(row int, lines []string) int {
	end := m.vimLineStartOffset(row, lines) + len(lines[row])
	if row < len(lines)-1 {
		end++
	}
	return end
}

// vimOperatorLineMotion applies the pending operator to the current line plus
// its immediate neighbor; callers with counts use vimOperatorLineMotionCount.
func (m *Model) vimOperatorLineMotion(direction int) {
	m.vimOperatorLineMotionCount(direction, 1)
}

// vimOperatorLineMotionCount applies a pending linewise operator over count
// lines starting at the current line in direction (+1 down, -1 up). Rust's
// counted dj/cj includes the current line plus count-1 neighbors.
func (m *Model) vimOperatorLineMotionCount(direction int, count int) {
	value := m.composer.Value()
	lines := strings.Split(value, "\n")
	row := m.composer.Line()
	if row < 0 || row >= len(lines) || count < 1 {
		m.cancelVimOperator()
		return
	}
	startRow, endRow := row, row
	for i := 0; i < count; i++ {
		if direction > 0 {
			if endRow+1 < len(lines) {
				endRow++
			} else {
				break
			}
		} else if startRow > 0 {
			startRow--
		} else {
			break
		}
	}
	start := m.vimLineStartOffset(startRow, lines)
	end := m.vimLineEndInclusive(endRow, lines)
	op := m.vimPendingOp
	m.applyVimOperatorValueRange(start, end)
	if op == "d" || op == "y" {
		m.vimCaptureRegister(value, start, end, strings.TrimSuffix(value[start:end], "\n"), true)
	}
}

// applyVimOperatorRange applies the pending operator (d delete, y yank,
// c change + insert) to the byte range [start, end) of the current line.
func (m *Model) applyVimOperatorRange(start, end int) {
	line := m.vimCurrentLine()
	if start < 0 {
		start = 0
	}
	if end > len(line) {
		end = len(line)
	}
	if start > end {
		start, end = end, start
	}
	m.applyVimOperatorValueRange(m.vimLineStartByteOffset()+start, m.vimLineStartByteOffset()+end)
}

// applyVimOperatorValueRange applies the pending operator to a byte range of
// the full composer value.
func (m *Model) applyVimOperatorValueRange(start, end int) {
	op := m.vimPendingOp
	m.vimPendingOp = ""
	m.vimPendingObject = ""
	if !m.vimApplyingFindEdit {
		m.clearVimFindChange()
	}
	value := m.composer.Value()
	if start < 0 {
		start = 0
	}
	if end > len(value) {
		end = len(value)
	}
	if start > end {
		start, end = end, start
	}
	deleteCount := m.vimLastDeleteCount
	startedEdit := m.vimBeginEdit()
	switch op {
	case "d":
		m.recordVimDelete(value[start:end])
		if deleteCount > 1 {
			m.vimLastDeleteCount = deleteCount
		}
		m.vimCaptureRegister(value, start, end, value[start:end], false)
		next := value[:start] + value[end:]
		m.composer.SetValue(next)
		m.composerElements = transformComposerElements(m.composerElements, value, next)
		m.vimSetCursorAtByteOffset(start)
		m.vimFinishEdit(startedEdit)
	case "y":
		m.vimCaptureRegister(value, start, end, value[start:end], false)
	case "c":
		m.vimCaptureRegister(value, start, end, value[start:end], false)
		next := value[:start] + value[end:]
		m.composer.SetValue(next)
		m.composerElements = transformComposerElements(m.composerElements, value, next)
		m.vimSetCursorAtByteOffset(start)
		m.vimInsert = true
		// Keep the transaction open so Esc commits the change + insert session
		// as one undo step.
		if !startedEdit {
			m.vimBeginEdit()
		}
	}
}

// jumpToVimBufferLine mirrors Rust vim_commands.rs jump_to_vim_buffer_line
// (#40958): with a pending operator it applies the operator over the buffer
// jump range (gg deletes/yanks/changes the start of the buffer through the end
// of the current line; G covers the current line through the end of the
// buffer). Without an operator it moves the cursor to the first non-blank of
// the first (gg) or last (G) buffer line.
func (m *Model) jumpToVimBufferLine(last bool) {
	op := m.vimPendingOp
	if op != "" {
		value := m.composer.Value()
		lines := strings.Split(value, "\n")
		row := m.composer.Line()
		if row < 0 || row >= len(lines) {
			m.cancelVimOperator()
			return
		}
		var start, end int
		if last {
			start, end = m.vimLineStartOffset(row, lines), len(value)
		} else {
			start, end = 0, m.vimLineEndInclusive(row, lines)
		}
		if start > end {
			start, end = end, start
		}
		m.applyVimOperatorValueRange(start, end)
		return
	}

	// Plain motion: move to the target line and land on its first non-blank.
	if last {
		for m.composer.Line() < m.composer.LineCount()-1 {
			m.composer.CursorDown()
		}
		m.composer.SetCursorColumn(0)
	} else {
		for m.composer.Line() > 0 {
			m.composer.CursorUp()
		}
		m.composer.SetCursorColumn(0)
	}
	m.vimCursorLineStartNonBlank()
}

// vimWordStartIndex returns the rune index of the start of the word under or
// before the cursor.
func vimWordStartIndex(runes []rune, from int) int {
	i := from
	if i >= len(runes) {
		i = len(runes) - 1
	}
	for i > 0 && isVimSpace(runes[i]) {
		i--
	}
	for i > 0 && !isVimSpace(runes[i-1]) {
		i--
	}
	return i
}

// vimWordAroundStart returns the byte offset of the start of the whitespace
// run immediately before the word (or the word start when none).
func vimWordAroundStart(line string, wordStart int) int {
	i := wordStart
	for i > 0 {
		r, size := utf8.DecodeLastRuneInString(line[:i])
		if !isVimSpace(r) {
			break
		}
		i -= size
	}
	return i
}

// vimWordAroundEnd returns the byte offset just after the whitespace run
// immediately following the word (or the word end when none).
func vimWordAroundEnd(line string, wordEnd int) int {
	i := wordEnd
	for i < len(line) {
		r, size := utf8.DecodeRuneInString(line[i:])
		if !isVimSpace(r) {
			break
		}
		i += size
	}
	return i
}

// vimEnclosingParens returns the byte range of the innermost enclosing
// parentheses around the cursor column in the current line.
func vimEnclosingParens(line string, col int) (int, int, bool) {
	if col < 0 {
		col = 0
	}
	if col > len(line) {
		col = len(line)
	}
	// Find the nearest unmatched '(' before the cursor, then the matching ')'.
	depth := 0
	open := -1
	for i := 0; i < col; i++ {
		if line[i] == '(' {
			if depth == 0 {
				open = i
			}
			depth++
		} else if line[i] == ')' {
			if depth > 0 {
				depth--
				if depth == 0 {
					open = -1
				}
			}
		}
	}
	if open < 0 {
		return 0, 0, false
	}
	close := -1
	depth = 0
	for i := open; i < len(line); i++ {
		switch line[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				close = i
				i = len(line)
			}
		}
	}
	if close < 0 {
		return 0, 0, false
	}
	return open, close, true
}

func vimPrevWordStart(runes []rune, from int) int {
	i := from
	// Skip spaces backward to the preceding word end.
	for i > 0 && isVimSpace(runes[i-1]) {
		i--
	}
	// Move back to the start of the word we are in.
	for i > 0 && !isVimSpace(runes[i-1]) {
		i--
	}
	return i
}

func vimWordEndIndex(runes []rune, from int) int {
	i := from
	// If the cursor is at the end of a word, advance to the next word.
	if i < len(runes) && !isVimSpace(runes[i]) && (i+1 >= len(runes) || isVimSpace(runes[i+1])) {
		i++
	}
	for i < len(runes) && isVimSpace(runes[i]) {
		i++
	}
	if i >= len(runes) {
		return len(runes)
	}
	for i+1 < len(runes) && !isVimSpace(runes[i+1]) {
		i++
	}
	return i
}
