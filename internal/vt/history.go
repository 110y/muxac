package vt

import "slices"

// history keeps the rows that went off the top of the main screen, as tmux
// keeps them in its history, so that they can be shown again: a terminal that
// attaches gets them in its own scrollback, and the screen takes them back
// as it has room for them.
//
// A row is kept as the bytes that draw it, which take much less memory than
// its cells.
type history struct {
	// lines is a ring of at most limit rows, oldest at start.
	lines []historyLine
	start int
	limit int
	// pushed counts the rows kept, along with the ones dropped for the
	// limit, and clears the times the history was cleared, which tell what
	// came after a Mark.
	pushed, clears int
	// rewinds counts the times rows of the history changed other than by
	// pushing new ones, the screen taking them back or a program drawing them
	// again, and floors holds after which row they changed the last times,
	// which tell whether rows from before a Mark changed.
	rewinds int
	floors  [16]int
}

// historyLine is a row of the history.
type historyLine struct {
	// b draws the row, but for the blanks that end it if it did not wrap.
	b []byte
	// width is the number of columns the row takes: up to the blanks that
	// end it, or all of them if it wrapped, but for the one left by a wide
	// character, which is not kept.
	width int
	// fill is the background of the blanks that end the row if it did not
	// wrap.
	fill color
	// wrapped is set when the row wrapped: the line goes on on the next row,
	// which a terminal that gets them both wraps at its own width, as long
	// as the next row goes on with it (see continues).
	wrapped bool
	// padded is set when the row wrapped before its last column, which a wide
	// character did not fit in, and startsWide when the row starts with a
	// wide character.
	padded, startsWide bool
}

// hasText reports whether the row shows something, as a row erased does not.
func (hl historyLine) hasText() bool {
	return hl.width > 0 || hl.wrapped
}

// push keeps l, dropping the oldest row if the history is full.
func (h *history) push(l *line) {
	if h.limit <= 0 {
		return
	}
	hl := newHistoryLine(l)
	h.pushed++
	if len(h.lines) < h.limit {
		h.lines = append(h.lines, hl)
		return
	}
	h.lines[h.start] = hl
	h.start = (h.start + 1) % len(h.lines)
}

// newHistoryLine returns l as a row of the history.
func newHistoryLine(l *line) historyLine {
	// The blanks that end a row that wrapped are part of the line, but for
	// the one left by a wide character.
	end, bg := l.textEnd(), color(0)
	if !l.wrapped {
		end, bg = trailingBlank(l)
	}
	// The row is drawn without erasing the rest of the line, which would
	// erase its last character on a terminal it fills: terminals draw it
	// where nothing is. Blanks with a background of their own are erased
	// with it where that is known not to happen (see appendLines).
	b, pen := appendText(nil, l, style{}, end)
	if pen != (style{}) {
		b = append(b, "\x1b[0m"...)
	}
	return historyLine{b: b, width: end, fill: bg, wrapped: l.wrapped, padded: l.wrapped && l.padded, startsWide: l.startsWide()}
}

// line draws hl again, at its own width, as a line as wide as the row if it
// wrapped, and wider by a column otherwise, which holds the background of
// the blanks that ended the row, or the blank left by a wide character.
func (hl historyLine) line() line {
	cols := hl.width
	if !hl.wrapped || hl.padded {
		cols++
	}
	scratch := New(Options{Cols: cols, Rows: 1})
	scratch.Feed(nil, hl.b)
	l := scratch.screens[0].lines[0]
	l.clear(hl.width, cols, hl.fill)
	l.wrapped, l.padded = hl.wrapped, hl.padded
	return l
}

// pop takes the newest row out of the history.
func (h *history) pop() (historyLine, bool) {
	if len(h.lines) == 0 {
		return historyLine{}, false
	}
	h.unring()
	hl := h.lines[len(h.lines)-1]
	h.lines = h.lines[:len(h.lines)-1]
	h.pushed--
	return hl, true
}

// The rows of the history are told apart by how many rows it had pushed when
// they went into it, from the oldest kept, pushed-len(lines)+1, to the newest,
// pushed.

// textsBefore returns the texts of the rows up to the end-th row pushed (see
// redrawText), oldest first, from as far back as they are, together, as long
// as size bytes of their keys (see textKey), and after which row they start.
func (h *history) textsBefore(end, size int) (int, []string) {
	base := h.pushed - len(h.lines)
	from := clamp(end, base, h.pushed)
	var texts []string
	for got := 0; from > base && got <= size; from-- {
		l := h.lines[(h.start+from-1-base)%len(h.lines)].line()
		text := redrawText(&l)
		texts = append(texts, text)
		// A rule the row starts with may go on from the row before it.
		got += max(len(textKey(text))-1, 0)
	}
	slices.Reverse(texts)
	return from, texts
}

// cut cuts the text of the row after the n-th row pushed after its first
// bytes bytes (see historyLine.cut).
func (h *history) cut(n, bytes int) {
	base := h.pushed - len(h.lines)
	if n < base || n >= h.pushed {
		return
	}
	hl := &h.lines[(h.start+n-base)%len(h.lines)]
	*hl = hl.cut(bytes)
	h.rewound(n)
}

// remove takes the rows after the from-th row pushed up to the to-th out of
// the history, which a program drew again (see resized).
func (h *history) remove(from, to int) {
	base := h.pushed - len(h.lines)
	from, to = max(from, base), min(to, h.pushed)
	if from >= to {
		return
	}
	h.unring()
	h.lines = slices.Delete(h.lines, from-base, to-base)
	h.pushed -= to - from
	floor := from
	if i := from - base - 1; i >= 0 && h.lines[i].wrapped {
		// The row before no longer goes on on the next one.
		l := h.lines[i].line()
		l.unwrap()
		h.lines[i] = newHistoryLine(&l)
		floor--
	}
	h.rewound(floor)
}

// insert puts rows back into the history after the at-th row pushed, which
// came back from it on a resize and that a program did not draw again (see
// resized). The oldest rows go out if it is then too long.
func (h *history) insert(at int, rows []historyLine) {
	if len(rows) == 0 || h.limit <= 0 {
		return
	}
	base := h.pushed - len(h.lines)
	at = clamp(at, base, h.pushed)
	h.unring()
	h.lines = slices.Insert(h.lines, at-base, rows...)
	h.pushed += len(rows)
	h.rewound(at)
	if extra := len(h.lines) - h.limit; extra > 0 {
		h.lines = slices.Delete(h.lines, 0, extra)
	}
}

// unring puts the rows of the history in order in lines, oldest first.
func (h *history) unring() {
	if h.start != 0 {
		h.lines = slices.Concat(h.lines[h.start:], h.lines[:h.start])
		h.start = 0
	}
}

// continuedBy reports whether the line of the newest row goes on on next, the
// first line of the screen.
func (h *history) continuedBy(next *line) bool {
	if len(h.lines) == 0 {
		return false
	}
	l := h.lines[(h.start+len(h.lines)-1)%len(h.lines)]
	return l.wrapped && continues(l.padded, !next.isBlank(), next.startsWide())
}

// unwrap marks the newest row as no longer going on on the first line of the
// screen, which the line it went on on moved away from. The row then ends
// with its last character, as one that did not wrap.
func (h *history) unwrap() {
	if len(h.lines) == 0 {
		return
	}
	hl := &h.lines[(h.start+len(h.lines)-1)%len(h.lines)]
	if !hl.wrapped {
		return
	}
	l := hl.line()
	l.unwrap()
	*hl = newHistoryLine(&l)
}

// rewound records that the rows after the floor-th row pushed changed: rows
// went out of the end of the history, or out of it or into it there.
func (h *history) rewound(floor int) {
	h.floors[h.rewinds%len(h.floors)] = floor
	h.rewinds++
}

func (h *history) clear() {
	h.lines = nil
	h.start = 0
	h.clears++
}

// Mark tells how far the history of a Terminal went at some point, for
// CatchUp to tell what came after it.
type Mark struct {
	pushed, clears, rewinds int
}

// Lost is the Mark of a terminal whose scrollback does not have the history
// as it went at any Mark, such as one that rewrapped its own lines as it was
// resized: CatchUp replaces its scrollback with the history.
var Lost = Mark{clears: -1}

// Changed reports whether the rows of the history changed since mark other
// than by new rows going into it, after the rows it had then or among them: a
// terminal that got the history as far as mark, and the output since, then
// does not show it as the history has it.
func (t *Terminal) Changed(mark Mark) bool {
	h := &t.history
	if mark.clears != h.clears || h.rewinds-mark.rewinds > len(h.floors) {
		return true
	}
	for r := mark.rewinds; r < h.rewinds; r++ {
		if h.floors[r%len(h.floors)] <= mark.pushed {
			return true
		}
	}
	return false
}

// Mark returns how far the history goes now.
func (t *Terminal) Mark() Mark {
	return Mark{pushed: t.history.pushed, clears: t.history.clears, rewinds: t.history.rewinds}
}

// kept reports whether the history still has every row it had at mark,
// with only rows that came after appended: it was neither cleared since, nor
// did its rows change before mark.
func (h *history) kept(mark Mark) bool {
	if mark.clears != h.clears || h.rewinds-mark.rewinds > len(h.floors) {
		return false
	}
	for r := mark.rewinds; r < h.rewinds; r++ {
		if h.floors[r%len(h.floors)] < mark.pushed {
			return false
		}
	}
	return true
}

// appendLines appends the rows kept since mark, oldest first, for a terminal
// of cols columns, each line followed by CR LF: a row whose line goes on on
// the next one is followed by it, which the terminal then wraps at its own
// width. It reports whether the line of the last row is left to go on, on
// the screen.
//
// The blanks that end a row with a background of their own are erased with
// it, as long as the row ends before the end of the row of the terminal,
// where erasing would erase its last character: if the rows of its line
// before it are as wide as the terminal, which wraps the line there as the
// screen did, and the row is narrower.
func (h *history) appendLines(b []byte, mark Mark, cols int) ([]byte, bool) {
	open := false
	// aligned tells whether the next row starts at the start of a row of the
	// terminal.
	aligned := true
	for i := h.since(mark); i < len(h.lines); i++ {
		l := h.lines[(h.start+i)%len(h.lines)]
		b = append(b, l.b...)
		if l.fill != 0 && aligned && l.width < cols {
			b = appendSGR(b, style{bg: l.fill})
			b = append(b, "\x1b[K\x1b[0m"...)
		}
		open = l.wrapped
		if i+1 < len(h.lines) {
			next := h.lines[(h.start+i+1)%len(h.lines)]
			open = open && continues(l.padded, next.hasText(), next.startsWide)
		}
		if !open {
			b = append(b, "\r\n"...)
			aligned = true
			continue
		}
		width := l.width
		if l.padded {
			width++
		}
		aligned = aligned && width == cols
	}
	return b, open
}

// since returns where the rows kept since mark start in lines, oldest first:
// the rows kept since the history was last cleared, as all of them are if
// that was after mark, number from pushed-len(lines).
func (h *history) since(mark Mark) int {
	if mark.clears != h.clears {
		return 0
	}
	return max(mark.pushed-(h.pushed-len(h.lines)), 0)
}

// lastLineFits reports whether the rows kept since mark of the line of the
// newest row are cols wide, the blank left by a wide character included, as
// a terminal of cols columns then wraps the line the same way.
func (h *history) lastLineFits(mark Mark, cols int) bool {
	first := h.since(mark)
	for i := len(h.lines) - 1; i >= first; i-- {
		hl := h.lines[(h.start+i)%len(h.lines)]
		width := hl.width
		if hl.padded {
			width++
		}
		if width != cols {
			return false
		}
		if i == first {
			break
		}
		// The line starts on this row unless the previous one goes on on it.
		prev := h.lines[(h.start+i-1)%len(h.lines)]
		if !prev.wrapped || !continues(prev.padded, hl.hasText(), hl.startsWide) {
			break
		}
	}
	return true
}

// saveScrolledOff keeps in the history the n lines that are about to scroll
// off the top of the scrolling region, if the region starts at the top of
// the screen, as the terminals that show the session, such as Neovim's,
// which gets the history, keep them in their scrollback: not lines scrolled
// off a region below the top, nor the whole region scrolled at once, which
// they erase instead.
func (t *Terminal) saveScrolledOff(n int) {
	if t.top == 0 && n < t.bottom-t.top+1 {
		t.saveLines(0, n)
	}
}

// saveLines keeps the lines [from, to) of the main screen in the history, if
// it is the screen shown.
func (t *Terminal) saveLines(from, to int) {
	if t.alt {
		return
	}
	lines := t.screens[0].lines
	if from < to {
		t.scrolledOff(lines[from:to])
	}
	for y := from; y < to; y++ {
		t.history.push(&lines[y])
	}
}
