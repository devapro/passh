// Package editor edits an entry (spec §5.6): the built-in form (Form and
// Run; LineInput serves the TUI's one-line prompts) and `passh edit
// --editor`, which opens the entry's text form (§4.3) in $EDITOR (Editor).
//
// The form keeps values exactly, renders every value through
// internal/sanitize (S4), masks the password with the fixed-length Mask and
// hides a revealed one after RevealDuration (S5), and never reads the system
// clipboard. The external editor gets the text only in a 0600 file inside a
// 0700 folder on tmpfs, which is wiped and removed afterwards, also on
// SIGINT, SIGTERM and SIGHUP (S1); the editor is started through
// internal/exec without a shell, with leak-safe flags for vim, neovim and
// nano (S8).
package editor

import (
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/devapro/passh/internal/gen"
	"github.com/devapro/passh/internal/i18n"
	"github.com/devapro/passh/internal/model"
	"github.com/devapro/passh/internal/sanitize"
)

// RevealDuration is how long a revealed password stays visible (S5).
const RevealDuration = 10 * time.Second

// Mask is what a hidden password looks like: always the same length, so it
// doesn't tell the password's length (S5).
const Mask = "••••••••"

// ErrCancelled is returned when the user cancels the form.
var ErrCancelled = i18n.NewError("cancelled")

// FormOptions configure a Form.
type FormOptions struct {
	// Title is the first line, e.g. "add work/gitlab". It is shown through
	// S4 escaping.
	Title string
	// Gen configures the generate key. The zero value makes 24 letters and
	// digits from crypto/rand.
	Gen gen.Options
	// Printer is the language of the form's own text: key help, messages,
	// the discard question, validation errors (§3.3). The zero Printer is
	// English. The labels are the field names (password, username, url,
	// tags, notes, and fields for the custom ones), the names of the text
	// form (§4.3) and of `show --field`: they are the same in every
	// language.
	Printer i18n.Printer
}

// The standard fields in focus order. The additional passwords (password
// rows) come between the password and the username; see Form.at.
const (
	fieldPassword = iota
	fieldUsername
	fieldURL
	fieldTags
	fieldNotes
	numFields
	numLines = fieldNotes // single-line fields come first
)

var fieldNames = [numFields]string{"password", "username", "url", "tags", "notes"}

const (
	labelWidth    = 8  // the longest standard name, "password"
	maxLabelWidth = 16 // a longer password row key is cut with "…"
	minValue      = 8  // the value column never gets narrower
)

// newPasswordPrefix is what the name of an added password gets in front:
// "admin" makes the field password-admin (model.IsPasswordKey).
const newPasswordPrefix = model.FieldPassword + "-"

var (
	styleTitle = lipgloss.NewStyle().Bold(true)
	styleFocus = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Cyan)
	styleFaint = lipgloss.NewStyle().Faint(true)
	styleError = lipgloss.NewStyle().Foreground(lipgloss.Red)
	styleWarn  = lipgloss.NewStyle().Foreground(lipgloss.Yellow)
)

type formState int

const (
	editing formState = iota
	submitted
	cancelled
)

var formIDs atomic.Uint64

// hideMsg hides a revealed password once RevealDuration has passed.
type hideMsg struct {
	form uint64
	seq  int
}

// secretRow is one additional password of the entry: a custom field whose
// key is a password key (model.IsPasswordKey), edited like the password.
type secretRow struct {
	key    string
	field  int // index in the original entry's Fields; -1 for one added in the form
	in     lineInput
	loaded string // the input's starting text
	err    string // inline error
}

// Form is the built-in entry form (§5.6): single-line inputs for
// password, the additional passwords, username, url and tags, and a text
// area for the notes.
//
// Embedding it in a Bubble Tea program:
//
//	f := editor.NewForm(entry, editor.FormOptions{Title: "edit " + path})
//	f.SetSize(w, h)            // the area the host gives it; again on resize
//	cmd := f.Init()
//	…
//	// in the host's Update, for every message the host doesn't handle
//	// itself, including the form's own timer messages:
//	f, cmd = f.Update(msg)
//	if f.Done() {
//		e, err := f.Result() // err is ErrCancelled when cancelled
//		…
//	}
//	// in the host's View:
//	content := f.View()
//
// The form doesn't act on tea.WindowSizeMsg itself: the host decides its
// size with SetSize. Values are rendered through S4 escaping; the password
// shows as Mask unless revealed.
//
// Keys: tab / shift+tab (or enter, up and down in single-line fields) move
// between fields; ctrl+s or alt+enter saves; esc or ctrl+c cancels, asking
// first when something changed; ctrl+r reveals the passwords for
// RevealDuration (again hides them); ctrl+g generates a password into the
// focused password row (else into the password); ctrl+o asks for a name
// and adds a password row; ctrl+l renames the focused password row. In the notes, enter starts a new line. Editing keys are the usual readline
// ones (ctrl+a, ctrl+e, ctrl+u, ctrl+k, ctrl+w, alt+b, alt+f, …).
//
// Line breaks: a single-line field never holds one. A paste into it loses
// one trailing line break (copying a line usually includes it); a paste
// with a line break inside is refused with a message. Pasted CRLF and CR in
// the notes become LF.
//
// Additional passwords: every custom field whose key is a password key
// (password, password-<name>, …) is a password row, masked and edited like
// the password, in stored order. ctrl+o adds one (password-<name>, appended
// to the fields); a row left or made empty is dropped on save, except an
// existing one the user didn't touch; ctrl+l renames a row (its field keeps
// its place and unknown keys). Other custom fields (model.Entry.Fields)
// aren't edited here; they are listed by key and kept exactly, as are the
// entry's id, path, times and unknown keys (of the entry and of every kept
// field). A value the user didn't change keeps its exact original value.
type Form struct {
	id   uint64
	opts FormOptions
	orig model.Entry

	in     [numLines]lineInput
	loaded [numLines]string // each input's starting text
	extras []secretRow      // the additional passwords, in form order
	notes  textArea
	notes0 string // the notes' starting text

	focus     int        // a position, see at
	naming    *lineInput // the name asked for a password row (ctrl+o, ctrl+l)
	renaming  int        // the row ctrl+l renames, or -1 when ctrl+o adds one
	revealed  bool
	revealSeq int

	width, height int

	errs       [numFields]string // inline errors per field
	status     string            // message above the key help
	statusErr  bool
	confirming bool // "discard changes?" is showing

	state  formState
	result model.Entry
}

// NewForm returns a form filled with e's content. For a new entry, pass an
// entry with only its path set (or nothing at all).
func NewForm(e model.Entry, opts FormOptions) *Form {
	f := &Form{
		id:     formIDs.Add(1),
		opts:   opts,
		orig:   e.Clone(),
		width:  80,
		height: 24,
	}
	vals := [numLines]string{e.Password, e.Username, e.URL, strings.Join(e.Tags, ", ")}
	for i, v := range vals {
		f.in[i] = newLineInput(v)
		f.loaded[i] = f.in[i].String()
	}
	for i, fl := range e.Fields {
		if model.IsPasswordKey(fl.Key) {
			in := newLineInput(fl.Value)
			f.extras = append(f.extras, secretRow{key: fl.Key, field: i, in: in, loaded: in.String()})
		}
	}
	f.notes = newTextArea(e.Notes)
	f.notes0 = f.notes.String()
	return f
}

// Focus positions: 0 is the password, 1…len(extras) the password rows, then
// username, url, tags and notes. Without password rows a position is the
// field's constant.

// slots is the number of focus positions.
func (f *Form) slots() int { return numFields + len(f.extras) }

// at returns the field at position pos (fieldPassword for a password row)
// and the index of the password row, or -1.
func (f *Form) at(pos int) (field, extra int) {
	switch n := len(f.extras); {
	case pos == 0:
		return fieldPassword, -1
	case pos <= n:
		return fieldPassword, pos - 1
	default:
		return pos - n, -1
	}
}

// posOf returns the position of a standard field.
func (f *Form) posOf(field int) int {
	if field == fieldPassword {
		return 0
	}
	return field + len(f.extras)
}

// focusField is the standard field of the focus (fieldPassword on a
// password row).
func (f *Form) focusField() int {
	field, _ := f.at(f.focus)
	return field
}

// input returns the single-line input at pos (not the notes).
func (f *Form) input(pos int) *lineInput {
	field, x := f.at(pos)
	if x >= 0 {
		return &f.extras[x].in
	}
	return &f.in[field]
}

// errAt returns the inline error of the field at pos.
func (f *Form) errAt(pos int) *string {
	field, x := f.at(pos)
	if x >= 0 {
		return &f.extras[x].err
	}
	return &f.errs[field]
}

// nameAt is the label of the field at pos: its name, or a password row's
// key.
func (f *Form) nameAt(pos int) string {
	field, x := f.at(pos)
	if x >= 0 {
		return f.extras[x].key
	}
	return fieldNames[field]
}

// Init returns no command: the form needs none to start.
func (f *Form) Init() tea.Cmd { return nil }

// SetSize sets the area the form is drawn in, in terminal cells.
func (f *Form) SetSize(width, height int) {
	f.width, f.height = max(width, 1), max(height, 1)
	f.scroll()
}

// Done reports whether the user saved or cancelled.
func (f *Form) Done() bool { return f.state != editing }

// Result returns the edited entry after the user saved: the original entry
// (id, path, times, other custom fields, unknown keys) with password, the
// additional passwords, username, url, tags and notes from the form, validated and normalized by
// model.Entry.NormalizeContent. After a cancel it returns ErrCancelled.
func (f *Form) Result() (model.Entry, error) {
	switch f.state {
	case submitted:
		return f.result.Clone(), nil
	case cancelled:
		return model.Entry{}, ErrCancelled
	}
	return model.Entry{}, i18n.NewError("the form is still open")
}

// Changed reports whether any value differs from what the form started
// with.
func (f *Form) Changed() bool {
	for i := range f.in {
		if f.in[i].String() != f.loaded[i] {
			return true
		}
	}
	for _, r := range f.extras {
		if r.field < 0 || r.in.String() != r.loaded || r.key != f.origKey(r) {
			return true
		}
	}
	return f.notes.String() != f.notes0
}

// Resume puts a saved form back into editing with every value as the user
// left it, e.g. after the host's save was refused. msg, if not empty, shows
// in the status line as an error. Changed still compares with the values
// the form started with, so esc asks before dropping the input. A form
// that is still open or was cancelled is left as it is.
func (f *Form) Resume(msg string) {
	if f.state != submitted {
		return
	}
	f.state = editing
	f.result = model.Entry{}
	f.confirming = false
	f.naming = nil
	f.setStatus(msg, msg != "")
	f.scroll()
}

// Update handles a message and returns the form and a command to run.
func (f *Form) Update(msg tea.Msg) (*Form, tea.Cmd) {
	if f.state != editing {
		return f, nil
	}
	var cmd tea.Cmd
	switch msg := msg.(type) {
	case hideMsg:
		if msg.form == f.id && msg.seq == f.revealSeq {
			f.hide()
		}
	case tea.PasteMsg:
		if f.confirming { // like any key: keep editing, drop the input
			f.confirming = false
			f.status = ""
			break
		}
		if f.naming != nil {
			f.pasteName(msg.Content)
			break
		}
		f.paste(msg.Content)
	case tea.KeyPressMsg:
		cmd = f.key(msg)
	}
	f.scroll()
	return f, cmd
}

func (f *Form) key(msg tea.KeyPressMsg) tea.Cmd {
	k := msg.String()
	if f.confirming {
		f.confirming = false
		f.status = ""
		if k == "esc" || k == "ctrl+c" {
			f.state = cancelled
		}
		return nil // any other key just closes the question
	}
	if f.naming != nil {
		f.nameKey(msg)
		return nil
	}
	switch k {
	case "ctrl+s", "alt+enter":
		f.submit()
		return nil
	case "esc", "ctrl+c":
		if !f.Changed() {
			f.state = cancelled
			return nil
		}
		f.confirming = true
		f.setStatus(f.opts.Printer.T("Discard the changes? esc: discard · any other key: keep editing"), false)
		return nil
	case "ctrl+r":
		return f.toggleReveal()
	case "ctrl+g":
		f.generate()
		return nil
	case "ctrl+o":
		in := newLineInput("")
		f.naming, f.renaming = &in, -1
		f.setStatus("", false)
		return nil
	case "ctrl+l":
		f.startRename()
		return nil
	case "tab":
		f.move(1)
		return nil
	case "shift+tab":
		f.move(-1)
		return nil
	}

	if f.focusField() == fieldNotes {
		before := f.notes.String()
		switch k {
		case "up", "ctrl+p":
			if !f.notes.vertical(-1, f.notesWidth()) {
				f.move(-1)
			}
		case "down", "ctrl+n":
			f.notes.vertical(1, f.notesWidth())
		default:
			if !f.notes.key(k, f.notesWidth(), f.notesHeight()) && typed(msg) {
				f.notes.insert([]rune(msg.Text))
			}
		}
		if f.notes.String() != before {
			f.errs[fieldNotes] = ""
		}
		return nil
	}

	switch k {
	case "enter", "down", "ctrl+n":
		f.move(1)
		return nil
	case "up", "ctrl+p":
		f.move(-1)
		return nil
	}
	in := f.input(f.focus)
	before := in.String()
	if !in.key(k, f.masked()) && typed(msg) {
		if f.masked() {
			in.pos = len(in.value)
		}
		in.insert([]rune(strings.Map(dropLineBreak, msg.Text)))
	}
	if in.String() != before {
		*f.errAt(f.focus) = ""
	}
	return nil
}

// nameKey handles a key while the name of a new password row is asked:
// enter adds the row, esc or ctrl+c closes the question, other keys edit
// the name.
func (f *Form) nameKey(msg tea.KeyPressMsg) {
	switch msg.String() {
	case "enter":
		f.nameEntered()
	case "esc", "ctrl+c":
		f.naming = nil
		f.setStatus("", false)
	default:
		if !f.naming.key(msg.String(), false) && typed(msg) {
			f.naming.insert([]rune(strings.Map(dropLineBreak, msg.Text)))
		}
	}
}

func (f *Form) pasteName(s string) {
	for _, suffix := range []string{"\r\n", "\n", "\r"} {
		if t, ok := strings.CutSuffix(s, suffix); ok {
			s = t
			break
		}
	}
	if !utf8.ValidString(s) || strings.ContainsAny(s, "\r\n") {
		f.setStatus(f.opts.Printer.T("paste refused: the name is one line of text"), true)
		return
	}
	f.naming.insert([]rune(s))
}

// startRename asks for a new name of the focused password row (ctrl+l),
// pre-filled with its current one.
func (f *Form) startRename() {
	_, x := f.at(f.focus)
	if x < 0 {
		f.setStatus(f.opts.Printer.T("ctrl+l renames an additional password: move to one first."), true)
		return
	}
	k := f.extras[x].key
	name, ok := strings.CutPrefix(k, newPasswordPrefix)
	if !ok && strings.EqualFold(k, model.FieldPassword) {
		name = ""
	} else if !ok {
		name = k
	}
	in := newLineInput(name)
	f.naming, f.renaming = &in, x
	f.setStatus("", false)
}

// nameEntered takes the answer to the name question: the key is
// password-<name>, or the name itself when it is already a password key;
// an empty name gives "password". It adds a row (ctrl+o), focused, or
// renames one (ctrl+l).
func (f *Form) nameEntered() {
	name := f.naming.String()
	k := newPasswordPrefix + name
	switch {
	case name == "":
		k = model.FieldPassword
	case model.IsPasswordKey(name):
		k = name
	}
	p := f.opts.Printer
	if !model.ValidFieldKey(k) || !model.IsPasswordKey(k) {
		f.setStatus(p.T("%s is not a valid name: use letters, digits, then also _ . -", sanitize.Line(name)), true)
		return
	}
	if k != model.FieldPassword && f.hasKey(k, f.renaming) {
		f.setStatus(p.T("The entry already has a field %s.", k), true)
		return
	}
	f.naming = nil
	if x := f.renaming; x >= 0 {
		old := f.extras[x].key
		f.extras[x].key = k
		f.focus = x + 1
		if old == k {
			f.setStatus("", false)
			return
		}
		f.setStatus(p.T("Renamed %s to %s.", old, k), false)
		return
	}
	f.extras = append(f.extras, secretRow{key: k, field: -1})
	f.focus = len(f.extras)
	f.setStatus(p.T("Added the password field %s; type the password or press ctrl+g. An empty one isn't saved.", k), false)
}

// hasKey reports whether a password row other than row skip is keyed k.
// Every original field with a password key is a row, and other fields
// can't have one, so the rows are all there is to compare with.
func (f *Form) hasKey(k string, skip int) bool {
	for i, r := range f.extras {
		if i != skip && r.key == k {
			return true
		}
	}
	return false
}

// origKey is the key a password row started with ("" for an added row).
func (f *Form) origKey(r secretRow) string {
	if r.field < 0 {
		return ""
	}
	return f.orig.Fields[r.field].Key
}

// typed reports whether msg is text to insert rather than a command key.
func typed(msg tea.KeyPressMsg) bool {
	return msg.Text != "" && !msg.Mod.Contains(tea.ModCtrl) && !msg.Mod.Contains(tea.ModAlt)
}

func dropLineBreak(r rune) rune {
	if r == '\n' || r == '\r' {
		return -1
	}
	return r
}

// masked reports whether a password input (the password or a password
// row) is focused and hidden.
func (f *Form) masked() bool { return f.focusField() == fieldPassword && !f.revealed }

func (f *Form) move(delta int) {
	n := f.slots()
	f.focus = (f.focus + delta + n) % n
	if f.masked() {
		in := f.input(f.focus)
		in.pos = len(in.value)
	}
	f.notes.goalX = -1
}

func (f *Form) paste(s string) {
	if !utf8.ValidString(s) {
		*f.errAt(f.focus) = f.opts.Printer.T("paste refused: the text is not valid UTF-8")
		return
	}
	if f.focusField() == fieldNotes {
		s = strings.ReplaceAll(s, "\r\n", "\n")
		s = strings.ReplaceAll(s, "\r", "\n")
		f.notes.insert([]rune(s))
		f.errs[fieldNotes] = ""
		return
	}
	// Copying a line usually copies its line break too.
	for _, suffix := range []string{"\r\n", "\n", "\r"} {
		if t, ok := strings.CutSuffix(s, suffix); ok {
			s = t
			break
		}
	}
	if strings.ContainsAny(s, "\r\n") {
		*f.errAt(f.focus) = f.opts.Printer.T("paste refused: %s is a single line and the text has line breaks", sanitize.Line(f.nameAt(f.focus)))
		return
	}
	in := f.input(f.focus)
	if f.masked() {
		in.pos = len(in.value)
	}
	in.insert([]rune(s))
	*f.errAt(f.focus) = ""
}

func (f *Form) toggleReveal() tea.Cmd {
	if f.revealed {
		f.hide()
		return nil
	}
	f.revealed = true
	f.revealSeq++
	f.setStatus(f.opts.Printer.T("Password shown; it hides again in %d s (ctrl+r hides it now).", int(RevealDuration/time.Second)), false)
	id, seq := f.id, f.revealSeq
	return tea.Tick(RevealDuration, func(time.Time) tea.Msg { return hideMsg{form: id, seq: seq} })
}

func (f *Form) hide() {
	if !f.revealed {
		return
	}
	f.revealed = false
	f.revealSeq++ // a pending timer no longer applies
	f.in[fieldPassword].pos = len(f.in[fieldPassword].value)
	for i := range f.extras {
		f.extras[i].in.pos = len(f.extras[i].in.value)
	}
	if !f.confirming && !f.statusErr {
		f.status = ""
	}
}

func (f *Form) generate() {
	pw, err := gen.Generate(f.opts.Gen)
	if err != nil {
		f.setStatus(f.opts.Printer.T("Generating a password failed: %v", err), true)
		return
	}
	pos := f.focus // the focused password row, else the password
	if f.focusField() != fieldPassword {
		pos = 0
	}
	*f.input(pos) = newLineInput(pw)
	*f.errAt(pos) = ""
	n := utf8.RuneCountInString(pw)
	if f.revealed {
		f.setStatus(f.opts.Printer.N(n, "Generated a new password (%d character); it is shown.",
			"Generated a new password (%d characters); it is shown.", n), false)
		return
	}
	f.setStatus(f.opts.Printer.N(n, "Generated a new password (%d character); ctrl+r shows it.",
		"Generated a new password (%d characters); ctrl+r shows it.", n), false)
}

func (f *Form) setStatus(s string, isErr bool) {
	f.status, f.statusErr = s, isErr
}

// value returns input i's text, or the original value exactly when the
// input wasn't changed.
func (f *Form) value(i int, orig string) string {
	if v := f.in[i].String(); v != f.loaded[i] {
		return v
	}
	return orig
}

func (f *Form) submit() {
	f.errs = [numFields]string{}
	for i := range f.extras {
		f.extras[i].err = ""
	}
	f.setStatus("", false)

	e := f.orig.Clone()
	e.Password = f.value(fieldPassword, f.orig.Password)
	e.Username = f.value(fieldUsername, f.orig.Username)
	e.URL = f.value(fieldURL, f.orig.URL)
	if v := f.in[fieldTags].String(); v != f.loaded[fieldTags] {
		tags, err := model.ParseTagList(v)
		if err != nil {
			f.errs[fieldTags] = f.opts.Printer.Error(err)
			f.focus = f.posOf(fieldTags)
			return
		}
		e.Tags = tags
	}
	e.Fields = f.fields()
	if v := f.notes.String(); v != f.notes0 {
		e.Notes = v
	}
	if err := e.NormalizeContent(); err != nil {
		f.setStatus(f.opts.Printer.Error(err), true)
		return
	}
	f.result = e
	f.state = submitted
}

// fields returns the custom fields as edited: the original ones in order,
// a password row's value where the user changed it, without the rows the
// user emptied, then the added rows that aren't empty. Every kept field
// keeps its unknown keys.
func (f *Form) fields() []model.Field {
	rows := make(map[int]*secretRow, len(f.extras))
	for i := range f.extras {
		if r := &f.extras[i]; r.field >= 0 {
			rows[r.field] = r
		}
	}
	out := make([]model.Field, 0, len(f.orig.Fields)+len(f.extras))
	for i, fl := range f.orig.Fields {
		if r, ok := rows[i]; ok {
			if v := r.in.String(); v != r.loaded {
				if v == "" {
					continue // emptied: the password row is removed
				}
				fl.Value = v
			}
			fl.Key = r.key // renamed with ctrl+l, unknown keys kept
		}
		out = append(out, fl) // Result returns a deep copy
	}
	for _, r := range f.extras {
		if v := r.in.String(); r.field < 0 && v != "" {
			out = append(out, model.Field{Key: r.key, Value: v})
		}
	}
	if len(out) == 0 && f.orig.Fields == nil {
		return nil
	}
	return out
}

// Layout.

// labelW is the width of the label column: the standard names, or the
// longest password row key up to maxLabelWidth.
func (f *Form) labelW() int {
	w := labelWidth
	for _, r := range f.extras {
		w = max(w, min(ansi.StringWidth(sanitize.Line(r.key)), maxLabelWidth))
	}
	return w
}

// prefixWidth is the focus marker, the label and the gap.
func (f *Form) prefixWidth() int { return 2 + f.labelW() + 2 }

func (f *Form) valueWidth() int { return max(f.width-f.prefixWidth(), minValue) }

// notesWidth is the text width inside the notes' "│ " gutter.
func (f *Form) notesWidth() int { return max(f.valueWidth()-2, 4) }

// spacious reports whether there is room for blank separator lines.
func (f *Form) spacious() bool { return f.height >= 16 }

// notesHeight is what is left for the notes after everything else.
func (f *Form) notesHeight() int {
	return max(f.height-f.fixedLines()-len(f.fieldsLines()), 1)
}

// fixedLines counts the lines besides the notes and the list of custom
// fields.
func (f *Form) fixedLines() int {
	used := numLines + len(f.extras) + len(f.helpLines()) + len(f.statusLines())
	if f.opts.Title != "" {
		used++
		if f.spacious() {
			used++
		}
	}
	for _, e := range f.errs {
		if e != "" {
			used++
		}
	}
	for _, r := range f.extras {
		if r.err != "" {
			used++
		}
	}
	if f.spacious() {
		used++ // blank line before the help
	}
	return used
}

// maxFieldsLines bounds the list of custom fields, so that the notes keep
// their room.
const maxFieldsLines = 3

// fieldsLines lays out the list of custom fields for the value column:
// wrapped at spaces by display width (translations are longer than the
// English; see wrapWords), on
// at most maxFieldsLines lines and no more than the height leaves besides
// one line of notes. When text is left out, the last line ends with "…".
// It is nil when the entry has no custom fields besides the password rows.
func (f *Form) fieldsLines() []string {
	var keys []string
	for _, fl := range f.orig.Fields {
		if !model.IsPasswordKey(fl.Key) {
			keys = append(keys, sanitize.Line(fl.Key))
		}
	}
	if len(keys) == 0 {
		return nil
	}
	text := f.opts.Printer.T("%s (kept as they are; edit them with --editor)", strings.Join(keys, ", "))
	w := f.valueWidth()
	lines := wrapWords(text, w)
	if limit := min(maxFieldsLines, max(f.height-f.fixedLines()-1, 1)); len(lines) > limit {
		lines = lines[:limit]
		lines[limit-1] = ansi.Truncate(lines[limit-1], w-1, "") + "…"
	}
	return lines
}

// wrapWords breaks text into lines of at most w columns of display width,
// at spaces only, so that a flag such as --editor or a key such as
// recovery-email stays whole; a word wider than a line is broken. Runs of
// spaces collapse.
func wrapWords(text string, w int) []string {
	var lines []string
	cur := ""
	for _, word := range strings.Fields(text) {
		if cur != "" {
			if ansi.StringWidth(cur)+1+ansi.StringWidth(word) <= w {
				cur += " " + word
				continue
			}
			lines = append(lines, cur)
		}
		parts := strings.Split(ansi.Hardwrap(word, w, false), "\n")
		lines = append(lines, parts[:len(parts)-1]...)
		cur = parts[len(parts)-1]
	}
	return append(lines, cur)
}

func (f *Form) scroll() {
	for i := range f.in {
		f.in[i].scroll(f.valueWidth())
	}
	for i := range f.extras {
		f.extras[i].in.scroll(f.valueWidth())
	}
	if f.naming != nil {
		f.naming.scroll(f.nameWidth())
	}
	f.notes.scroll(f.notesWidth(), f.notesHeight())
}

// padLabel right-aligns a label in the label column, cut with "…" when it
// is wider.
func (f *Form) padLabel(s string) string {
	w := f.labelW()
	s = ansi.Truncate(sanitize.Line(s), w, "…")
	return strings.Repeat(" ", max(w-ansi.StringWidth(s), 0)) + s
}

func (f *Form) label(pos int) string {
	marker := " "
	name := f.padLabel(f.nameAt(pos))
	switch {
	case *f.errAt(pos) != "":
		name = styleError.Render(name)
		if pos == f.focus {
			marker = styleError.Render("›")
		}
	case pos == f.focus:
		marker = styleFocus.Render("›")
		name = styleFocus.Render(name)
	}
	return marker + " " + name + "  "
}

// passwordView shows the password (pos 0) or a password row: the Mask, or
// the value while revealed.
func (f *Form) passwordView(pos int) string {
	in := f.input(pos)
	loaded, renamed := f.loaded[fieldPassword], false
	if _, x := f.at(pos); x >= 0 {
		r := f.extras[x]
		loaded, renamed = r.loaded, r.field >= 0 && r.key != f.origKey(r)
	}
	focused := f.focus == pos
	if f.revealed {
		return in.view(f.valueWidth(), focused)
	}
	var s string
	if focused {
		s = styleCursor.Render(" ")
	}
	if len(in.value) > 0 {
		s = Mask + s
	} else {
		s += styleFaint.Render(f.opts.Printer.T("(empty)"))
	}
	if in.String() != loaded || renamed {
		s += styleFaint.Render(" " + f.opts.Printer.T("changed"))
	}
	return s
}

// nameLabel is the question shown while a password row is being named.
func (f *Form) nameLabel() string {
	if f.renaming >= 0 {
		return f.opts.Printer.T("New name of %s:", sanitize.Line(f.extras[f.renaming].key)) + " " + newPasswordPrefix
	}
	return f.opts.Printer.T("Name of the new password:") + " " + newPasswordPrefix
}

// nameWidth is the room for the typed name after nameLabel.
func (f *Form) nameWidth() int {
	return max(f.width-ansi.StringWidth(f.nameLabel()), minValue)
}

func (f *Form) statusLines() []string {
	if f.naming != nil {
		lines := []string{f.nameLabel() + f.naming.view(f.nameWidth(), true)}
		if f.status != "" {
			lines = append(lines, strings.Split(ansi.Wrap(sanitize.Line(f.status), f.width, ""), "\n")...)
		}
		return lines
	}
	if f.status == "" {
		return nil
	}
	return strings.Split(ansi.Wrap(sanitize.Line(f.status), f.width, ""), "\n")
}

// helpLines lists the keys, wrapped between items.
func (f *Form) helpLines() []string {
	p := f.opts.Printer
	var items []string
	if f.naming != nil {
		ok := p.T("enter add")
		if f.renaming >= 0 {
			ok = p.T("enter rename")
		}
		items = []string{ok, p.T("esc cancel")}
	} else {
		items = []string{p.T("ctrl+s save"), p.T("esc cancel"), p.T("tab next")}
		if f.focusField() == fieldNotes {
			items = append(items, p.T("enter new line"))
		}
		if f.revealed {
			items = append(items, p.T("ctrl+r hide password"))
		} else {
			items = append(items, p.T("ctrl+r show password"))
		}
		items = append(items, p.T("ctrl+g generate"), p.T("ctrl+o add password"))
		if _, x := f.at(f.focus); x >= 0 {
			items = append(items, p.T("ctrl+l rename"))
		}
	}

	const sep = " · "
	var lines []string
	cur := ""
	for _, it := range items {
		switch {
		case cur == "":
			cur = it
		case ansi.StringWidth(cur+sep+it) <= f.width:
			cur += sep + it
		default:
			lines = append(lines, cur)
			cur = it
		}
	}
	return append(lines, cur)
}

// View renders the form: at most the size given to SetSize when it fits.
func (f *Form) View() string {
	var lines []string
	add := func(s string) { lines = append(lines, ansi.Truncate(s, f.width, "")) }
	prefixWidth := f.prefixWidth()
	errLine := func(pos int) {
		if e := *f.errAt(pos); e != "" {
			add(strings.Repeat(" ", prefixWidth) + styleError.Render(sanitize.Line(e)))
		}
	}

	if f.opts.Title != "" {
		add(styleTitle.Render(sanitize.Line(f.opts.Title)))
		if f.spacious() {
			add("")
		}
	}

	focusLine := 0 // the line of the focused field, kept in view below
	for pos := 0; pos <= len(f.extras); pos++ {
		if pos == f.focus {
			focusLine = len(lines)
		}
		add(f.label(pos) + f.passwordView(pos))
		errLine(pos)
	}
	for i := fieldUsername; i < numLines; i++ {
		pos := f.posOf(i)
		if pos == f.focus {
			focusLine = len(lines)
		}
		add(f.label(pos) + f.in[i].view(f.valueWidth(), f.focus == pos))
		errLine(pos)
	}

	gutter := styleFaint.Render("│") + " "
	notesPos := f.posOf(fieldNotes)
	if f.focus == notesPos {
		focusLine = len(lines)
	}
	for j, row := range f.notes.view(f.notesWidth(), f.notesHeight(), f.focus == notesPos) {
		prefix := strings.Repeat(" ", prefixWidth)
		if j == 0 {
			prefix = f.label(notesPos)
		}
		add(prefix + gutter + row)
	}
	errLine(notesPos)

	for j, l := range f.fieldsLines() {
		prefix := strings.Repeat(" ", prefixWidth)
		if j == 0 {
			prefix = "  " + f.padLabel("fields") + "  "
		}
		add(prefix + styleFaint.Render(l))
	}
	body := lines
	lines = nil

	style := styleFaint
	if f.statusErr {
		style = styleError
	} else if f.confirming {
		style = styleWarn
	}
	if f.spacious() {
		add("")
	}
	for _, l := range f.statusLines() {
		add(style.Render(l))
	}
	help := f.helpLines()
	for _, l := range help {
		add(styleFaint.Render(l))
	}
	return strings.Join(fitLines(body, lines, len(help), focusLine, f.height), "\n")
}

// fitLines joins the form's body and footer (status, then help lines
// last) into at most height lines when they don't fit: the help is cut to
// its first line, then the body shows a window around focusLine. Many
// password rows on a small terminal need this; the notes already shrink
// to one line before.
func fitLines(body, footer []string, help, focusLine, height int) []string {
	if len(body)+len(footer) > height && help > 1 {
		footer = footer[:len(footer)-help+1]
	}
	if room := max(height-len(footer), 1); len(body) > room {
		start := min(max(focusLine-room/2, 0), len(body)-room)
		body = body[start : start+room]
	}
	return append(body, footer...)
}
