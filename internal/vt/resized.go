package vt

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// resized follows what resizes of the main screen do to the history until the
// program draws the screen anew, for the history to have every line once,
// none missing. A resize rewraps the lines of the screen: when they take more
// rows, the rows at the top go into the history, and when they take fewer, or
// the screen gets taller, rows come back from the history. A program that
// draws its screen anew once its size changes, as Claude Code does, erases the
// screen and draws it from the first of its rows that it takes to be still
// there, which it tells its own way: the rows of the history it draws again
// would be there twice, and the rows of the screen before the ones it draws
// would be gone. So once the program has drawn the screen anew in a
// synchronized update, the history is made to end where the program started
// drawing, in what the history and the screen it erased showed: the rows of
// the history from there go out of it, and the rows of the screen before
// there go into it. A program that does not draw the screen anew in a
// synchronized update leaves the history as the resizes made it, but for the
// rows they took back, which go back into it if the screen was erased. A
// screen drawn anew in a synchronized update with no resize before is checked
// the same way, as the program may draw anew once more for a size it got
// before, its redraws coming after the resizes.
type resized struct {
	// armed is set from a resize until the program draws the main screen anew,
	// or draws on it otherwise.
	armed bool
	// boundary is how many rows the history had pushed before the first of
	// the resizes.
	boundary int
	// taken are the rows from before boundary that the resizes took back from
	// the history, oldest first.
	taken []historyLine
	// redrawing is set once the program erased the whole main screen after
	// the last resize, which then showed screen while the history had pushed
	// erased rows, and drawn holds the texts of the rows that went into the
	// history from the top of the screen since, oldest first.
	redrawing bool
	screen    []line
	erased    int
	drawn     []string
}

// armResize starts following a resize of the main screen.
func (t *Terminal) armResize() {
	if t.resized.redrawing {
		// The program did not finish drawing the screen anew.
		t.settleResize()
	}
	r := &t.resized
	if !r.armed {
		*r = resized{armed: true, boundary: t.history.pushed}
	}
	r.redrawing = false
}

// tookBack records that a resize took back hl, the newest row of the history,
// which then had pushed pushed rows.
func (r *resized) tookBack(hl historyLine, pushed int) {
	if r.armed && pushed < r.boundary {
		r.taken = slices.Insert(r.taken, 0, hl)
	}
}

// pushedBack records that a resize pushed rows into the history. Rows from
// before boundary that resizes took back may be among them, rewrapped: the
// history then stays as the resizes made it.
func (r *resized) pushedBack() {
	if len(r.taken) > 0 {
		*r = resized{}
	}
}

// erasingScreen records that the program erases the whole screen, which it
// then draws anew.
func (t *Terminal) erasingScreen() {
	if t.alt {
		return
	}
	if t.resized.redrawing {
		// The program draws the screen anew once more.
		t.settleResize()
	}
	r := &t.resized
	if !r.armed {
		if !t.modes.syncOutput {
			return
		}
		*r = resized{armed: true, boundary: t.history.pushed}
	}
	lines := t.screens[0].lines
	r.screen = make([]line, len(lines))
	for y := range lines {
		r.screen[y] = lines[y]
		r.screen[y].cells = slices.Clone(lines[y].cells)
	}
	r.redrawing, r.erased, r.drawn = true, t.history.pushed, nil
}

// drawing records that the program draws a character. Outside a synchronized
// update, it draws on the screen without drawing it anew in one: the history
// stays as the resizes made it, but for the rows they took back, which go
// back into it if the screen was erased since.
func (t *Terminal) drawing() {
	r := t.resized
	if !r.armed || t.modes.syncOutput {
		return
	}
	t.resized = resized{}
	if r.redrawing {
		t.history.insert(r.erased, r.taken)
	}
}

// scrolledOff records that the rows at the top of the screen go into the
// history, as the program draws them anew or draws on the screen otherwise.
func (t *Terminal) scrolledOff(rows []line) {
	r := &t.resized
	if !r.armed {
		return
	}
	if !r.redrawing {
		t.resized = resized{}
		return
	}
	for i := range rows {
		r.drawn = append(r.drawn, redrawText(&rows[i]))
	}
}

// settleResize stops following the resizes. If the program drew the screen
// anew since, the history then ends where the program started drawing (see
// redrawStart), in the rows at the end of the history followed by the rows of
// the screen it erased: the rows of the history from there go out of it, and
// the rows of the screen before there go into it. A row the program started
// drawing within keeps its text from before there. If the program did not
// start drawing in them, the rows the resizes took back go back into the
// history.
func (t *Terminal) settleResize() {
	r := t.resized
	t.resized = resized{}
	if !r.armed || !r.redrawing {
		return
	}
	var drawn strings.Builder
	for _, s := range r.drawn {
		drawn.WriteString(s)
	}
	if !t.alt {
		for y := range t.screens[0].lines {
			drawn.WriteString(redrawText(&t.screens[0].lines[y]))
		}
	}
	key := textKey(drawn.String())

	// The program cannot have drawn again more rows of the history than the
	// text it drew holds.
	h := &t.history
	end := max(r.erased, h.pushed-len(h.lines))
	from, texts := h.textsBefore(end, len(key))
	kept := len(texts)
	for i := range r.screen {
		texts = append(texts, redrawText(&r.screen[i]))
	}
	row, within, ok := redrawStart(texts, kept, key)
	switch {
	case !ok:
		h.insert(end, r.taken)
	case row < kept:
		n := from + row
		if within > 0 {
			h.cut(n, within)
			n++
		}
		h.remove(n, end)
	default:
		var rows []historyLine
		for i := range r.screen[:row-kept] {
			rows = append(rows, newHistoryLine(&r.screen[i]))
		}
		switch {
		case within > 0:
			rows = append(rows, cutRow(r.screen[row-kept], within))
		case row > kept && r.screen[row-kept-1].wrapped:
			// The row no longer goes on on the next one, which the program
			// drew anew.
			l := r.screen[row-kept-1]
			l.unwrap()
			rows[len(rows)-1] = newHistoryLine(&l)
		}
		h.insert(end, rows)
	}
}

// redrawStart returns where the program started drawing what the key of its
// text shows (see textKey), in rows: the texts of the rows at the end of the
// history, of which there are kept, followed by the rows of the screen it
// erased (see redrawText). That is the first place from which the text of the
// rows starts what the program drew, up to the end of the row after the one
// the place is in, or past the second row of the screen if that comes later:
// the row, how far in its text if within it, and whether there is such a
// place.
func redrawStart(rows []string, kept int, key string) (int, int, bool) {
	joined := strings.Join(rows, "")
	starts := make([]int, len(rows)+1)
	for i, s := range rows {
		starts[i+1] = starts[i] + len(s)
	}
	joinedKey, at := keyOffsets(joined)
	// The program starts drawing at the start of a row, or within one, where
	// it wraps the line itself, at the text that starts what it drew.
	places := slices.Clone(starts[:len(rows)])
	head := []rune(key)[:min(8, utf8.RuneCountInString(key))]
	if len(head) > 0 && head[0] != '\n' && !isRule(head[0]) {
		for p := 0; ; {
			i := strings.Index(joined[p:], string(head))
			if i < 0 {
				break
			}
			places = append(places, p+i)
			p += i + utf8.RuneLen(head[0])
		}
	}
	slices.Sort(places)
	for _, p := range slices.Compact(places) {
		row, _ := slices.BinarySearch(starts[:len(rows)], p+1)
		row--
		for row > 0 && starts[row-1] == p {
			row--
		}
		end := starts[min(max(row+2, kept+2), len(rows))]
		// Blank rows alone do not tell where the program drew from.
		if strings.Trim(joined[p:end], "\n") == "" {
			continue
		}
		// The key from p on starts with the rule p is at, even within a run
		// of rules, which the key of joined made one.
		lead := ""
		if r, _ := utf8.DecodeRuneInString(joined[p:]); p > 0 && isRule(r) {
			if prev, _ := utf8.DecodeLastRuneInString(joined[:p]); isRule(prev) {
				lead = string(r)
			}
		}
		if strings.HasPrefix(key, lead) && strings.HasPrefix(key[len(lead):], joinedKey[at[p]:at[end]]) {
			return row, p - starts[row], true
		}
	}
	return 0, 0, false
}

// keyOffsets returns the key of s (see textKey), along with where in it the
// key of what starts at each place in s starts, up to len(s).
func keyOffsets(s string) (string, []int) {
	var b strings.Builder
	at := make([]int, len(s)+1)
	rule := false
	for i, r := range s {
		at[i] = b.Len()
		if !isRule(r) || !rule {
			b.WriteRune(r)
		}
		rule = isRule(r)
	}
	at[len(s)] = b.Len()
	return b.String(), at
}

// redrawText returns the text of l the way a program shows it again when it
// draws it at another width: without the spaces, which wrapping at another
// place adds or drops, and as a line break if l is blank, which wrapping does
// not add.
func redrawText(l *line) string {
	if l.isBlank() {
		return "\n"
	}
	var b strings.Builder
	for _, c := range l.cells[:l.textEnd()] {
		if c.width == 0 || c.r == 0 || unicode.IsSpace(c.r) {
			continue
		}
		b.WriteRune(c.r)
		b.WriteString(c.comb)
	}
	return b.String()
}

// cut returns hl with its text after the first n bytes of it (see
// redrawText) cut off, the rest, which a program drew again, as a row that
// does not go on on the next one.
func (hl historyLine) cut(n int) historyLine {
	return cutRow(hl.line(), n)
}

// cutRow returns l as a row of the history, cut as historyLine.cut does.
func cutRow(l line, n int) historyLine {
	l.cells = slices.Clone(l.cells)
	got, end := 0, 0
	for x := 0; x < l.textEnd() && got < n; x++ {
		c := l.cells[x]
		if c.width == 0 || c.r == 0 || unicode.IsSpace(c.r) {
			continue
		}
		got += utf8.RuneLen(c.r) + len(c.comb)
		end = x + int(c.width)
	}
	l.clear(end, len(l.cells), 0)
	l.unwrap()
	return newHistoryLine(&l)
}

// textKey returns s, texts redrawText returned, with every run of
// box-drawing and block characters made its first one: a program draws its
// rules, such as the ones around Claude Code's prompt, as wide as its screen.
func textKey(s string) string {
	var b strings.Builder
	rule := false
	for _, r := range s {
		if !isRule(r) || !rule {
			b.WriteRune(r)
		}
		rule = isRule(r)
	}
	return b.String()
}

// isRule reports whether r is a box-drawing or block character.
func isRule(r rune) bool {
	return r >= 0x2500 && r <= 0x259f
}
