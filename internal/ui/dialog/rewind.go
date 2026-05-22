package dialog

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/ui/common"
	"github.com/charmbracelet/crush/internal/ui/list"
	"github.com/charmbracelet/crush/internal/ui/styles"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/sahilm/fuzzy"
)

// RewindMode represents the mode of the rewind dialog.
type RewindMode int

const (
	RewindModeSelect RewindMode = iota
	RewindModeConfirm
)

const confirmOptions = 3

// RewindActionType represents the type of rewind action to perform.
type RewindActionType int

const (
	RewindAndRevert RewindActionType = iota
	RewindOnly
	RevertOnly
)

// ActionRewind is sent when a rewind action is confirmed.
type ActionRewind struct {
	ActionType RewindActionType
	MessageID  string
}

// RewindID is the identifier for the rewind dialog.
const RewindID = "rewind"

// Rewind represents the rewind dialog.
type Rewind struct {
	com       *common.Common
	help      help.Model
	list      *list.FilterableList
	sessionID string
	messages  []message.Message
	mode      RewindMode
	confirmSelected int
	filterQuery     string
	keyMap          struct {
		Select      key.Binding
		Next        key.Binding
		Previous    key.Binding
		UpDown      key.Binding
		Close       key.Binding
		RewindRevert key.Binding
		RewindOnly  key.Binding
		RevertOnly  key.Binding
		Cancel      key.Binding
	}
}

var _ Dialog = (*Rewind)(nil)

// NewRewind creates a new Rewind dialog.
func NewRewind(com *common.Common, sessionID string) (*Rewind, error) {
	msgs, err := com.Workspace.ListUserMessages(context.TODO(), sessionID)
	if err != nil {
		return nil, fmt.Errorf("list user messages: %w", err)
	}
	if len(msgs) == 0 {
		return nil, fmt.Errorf("no user messages to rewind to")
	}

	r := &Rewind{
		com:       com,
		sessionID: sessionID,
		messages:  msgs,
		mode:      RewindModeSelect,
	}

	help := help.New()
	help.Styles = com.Styles.DialogHelpStyles()
	r.help = help

	// Reverse msgs so oldest is first (top of list).
	// ListUserMessages returns DESC order; we want ASC order for display.
	for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
		msgs[i], msgs[j] = msgs[j], msgs[i]
	}

	fitems := make([]list.FilterableItem, len(msgs))
	for i, m := range msgs {
		fitems[i] = newRewindItem(com.Styles, i, m)
	}

	r.list = list.NewFilterableList(fitems...)
	r.list.Focus()
	r.list.SetSelected(len(msgs) - 1) // last item = newest message

	r.keyMap.Select = key.NewBinding(
		key.WithKeys("enter", "tab"),
		key.WithHelp("enter", "choose"),
	)
	r.keyMap.Next = key.NewBinding(
		key.WithKeys("down", "ctrl+n"),
		key.WithHelp("↓", "next"),
	)
	r.keyMap.Previous = key.NewBinding(
		key.WithKeys("up", "ctrl+p"),
		key.WithHelp("↑", "previous"),
	)
	r.keyMap.UpDown = key.NewBinding(
		key.WithKeys("up", "down"),
		key.WithHelp("↑↓", "choose"),
	)
	r.keyMap.Close = CloseKey
	r.keyMap.RewindRevert = key.NewBinding(
		key.WithKeys("enter", "1"),
		key.WithHelp("↩/1", "rewind + revert"),
	)
	r.keyMap.RewindOnly = key.NewBinding(
		key.WithKeys("2"),
		key.WithHelp("2", "rewind only"),
	)
	r.keyMap.RevertOnly = key.NewBinding(
		key.WithKeys("3"),
		key.WithHelp("3", "revert only"),
	)
	r.keyMap.Cancel = CloseKey

	return r, nil
}

// ID implements Dialog.
func (r *Rewind) ID() string {
	return RewindID
}

// HandleMsg implements Dialog.
func (r *Rewind) HandleMsg(msg tea.Msg) Action {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch r.mode {
		case RewindModeConfirm:
			switch {
			case key.Matches(msg, r.keyMap.RewindRevert):
				return r.confirmRewind(RewindAndRevert)
			case key.Matches(msg, r.keyMap.RewindOnly):
				return r.confirmRewind(RewindOnly)
			case key.Matches(msg, r.keyMap.RevertOnly):
				return r.confirmRewind(RevertOnly)
			case key.Matches(msg, r.keyMap.Cancel):
				r.mode = RewindModeSelect
			case key.Matches(msg, r.keyMap.Previous):
				r.confirmSelected = max(0, (r.confirmSelected-1+confirmOptions)%confirmOptions)
			case key.Matches(msg, r.keyMap.Next):
				r.confirmSelected = min(confirmOptions-1, (r.confirmSelected+1)%confirmOptions)
			}
		default:
			switch {
			case key.Matches(msg, r.keyMap.Close):
				return ActionClose{}
			case key.Matches(msg, r.keyMap.Previous):
				r.list.Focus()
				if r.list.IsSelectedFirst() {
					r.list.SelectLast()
				} else {
					r.list.SelectPrev()
				}
				r.list.ScrollToSelected()
			case key.Matches(msg, r.keyMap.Next):
				r.list.Focus()
				if r.list.IsSelectedLast() {
					r.list.SelectFirst()
				} else {
					r.list.SelectNext()
				}
				r.list.ScrollToSelected()
			case key.Matches(msg, r.keyMap.Select):
				item := r.selectedItem()
				if item != nil {
					r.mode = RewindModeConfirm
				}
			default:
				// Handle filtering: printable char keys build the query, backspace removes last char.
				s := msg.String()
				if len(s) == 1 && s[0] >= ' ' && s[0] <= '~' && s[0] != 0 {
					r.filterQuery += s
					r.list.SetFilter(r.filterQuery)
				} else if key.Matches(msg, key.NewBinding(key.WithKeys("backspace", "delete"))) && len(r.filterQuery) > 0 {
					r.filterQuery = r.filterQuery[:len(r.filterQuery)-1]
					r.list.SetFilter(r.filterQuery)
				}
			}
		}
	}
	return nil
}

// Draw implements Dialog.
func (r *Rewind) Draw(scr uv.Screen, area uv.Rectangle) *tea.Cursor {
	t := r.com.Styles
	width := max(0, min(defaultDialogMaxWidth, area.Dx()-t.Dialog.View.GetHorizontalBorderSize()))
	height := max(0, min(defaultDialogHeight+8, area.Dy()-t.Dialog.View.GetVerticalBorderSize()))
	innerWidth := width - t.Dialog.View.GetHorizontalFrameSize()
	heightOffset := t.Dialog.Title.GetVerticalFrameSize() + titleContentHeight +
		t.Dialog.View.GetVerticalFrameSize()

	r.list.SetSize(innerWidth, max(3, height-heightOffset))
	r.help.SetWidth(innerWidth)

	rc := NewRenderContext(t, width)

	switch r.mode {
	case RewindModeSelect:
		rc.Title = "Rewind Session"
		rc.TitleInfo = fmt.Sprintf(" %d turns", len(r.messages))
		listContent := r.list.Render()
		if r.filterQuery != "" {
			listContent = "filter: " + r.filterQuery + "\n" + listContent
		}
		listView := t.Dialog.List.Height(r.list.Height()).Render(listContent)
		rc.AddPart(listView)
		rc.Help = r.help.View(r)
	case RewindModeConfirm:
		rc.Title = "Confirm Rewind"
		item := r.selectedItem()
		if item == nil {
			break
		}
		preview := shortenText(item.message.Content().Text, 80)
		rc.AddPart(t.Dialog.View.Render("Rewind to: " + preview))
		rc.AddPart("")

		opts := []string{"Rewind + Revert files", "Rewind only (keep files)", "Revert files only (keep history)"}
		for i, opt := range opts {
			marker := "  "
			style := t.Dialog.NormalItem
			if r.confirmSelected == i {
				marker = "▸ "
				style = t.Dialog.SelectedItem
			}
			rc.AddPart(marker + style.Render(fmt.Sprintf("[%d] %s", i+1, opt)))
		}
		rc.AddPart("")
	}

	view := rc.Render()
	DrawCenterCursor(scr, area, view, nil)
	return nil
}

func (r *Rewind) selectedItem() *RewindItem {
	if item := r.list.SelectedItem(); item != nil {
		return item.(*RewindItem)
	}
	return nil
}

func (r *Rewind) confirmRewind(action RewindActionType) Action {
	item := r.selectedItem()
	if item == nil {
		return nil
	}
	r.mode = RewindModeSelect
	return ActionRewind{
		ActionType: action,
		MessageID:  item.message.ID,
	}
}

// ShortHelp implements [help.KeyMap].
func (r *Rewind) ShortHelp() []key.Binding {
	switch r.mode {
	case RewindModeConfirm:
		return []key.Binding{
			r.keyMap.RewindRevert,
			r.keyMap.Cancel,
		}
	default:
		return []key.Binding{
			r.keyMap.UpDown,
			r.keyMap.Select,
			r.keyMap.Close,
		}
	}
}

// FullHelp implements [help.KeyMap].
func (r *Rewind) FullHelp() [][]key.Binding {
	slice := r.ShortHelp()
	var m [][]key.Binding
	for i := 0; i < len(slice); i += 4 {
		end := min(i+4, len(slice))
		m = append(m, slice[i:end])
	}
	return m
}

// RewindItem represents a single user message in the rewind list.
type RewindItem struct {
	*list.Versioned
	t       *styles.Styles
	idx     int
	message message.Message
	m       fuzzy.Match
	cache   map[int]string
	focused bool
}

var _ ListItem = (*RewindItem)(nil)

func newRewindItem(t *styles.Styles, idx int, msg message.Message) *RewindItem {
	return &RewindItem{
		Versioned: list.NewVersioned(),
		t:         t,
		idx:       idx,
		message:   msg,
	}
}

func (r *RewindItem) Finished() bool {
	return true
}

func (r *RewindItem) ID() string {
	return r.message.ID
}

func (r *RewindItem) Filter() string {
	return r.message.Content().Text
}

func (r *RewindItem) SetFocused(focused bool) {
	if r.focused == focused {
		return
	}
	r.cache = nil
	r.focused = focused
	r.Bump()
}

func (r *RewindItem) SetMatch(m fuzzy.Match) {
	if sameFuzzyMatch(r.m, m) {
		return
	}
	r.cache = nil
	r.m = m
	r.Bump()
}

func (r *RewindItem) Render(width int) string {
	text := strings.ReplaceAll(r.message.Content().Text, "\n", " ")
	shortTime := shortDuration(time.Unix(r.message.CreatedAt, 0))
	prefix := fmt.Sprintf("#%d  %s  ", r.idx+1, shortTime)
	prefixRunes := utf8.RuneCountInString(prefix)
	line := prefix + shortenText(text, max(10, width-prefixRunes))

	var item string
	if r.focused {
		item = r.t.Dialog.SelectedItem.Render(line)
	} else {
		item = r.t.Dialog.NormalItem.Render(line)
	}

	if r.focused && r.m.Score > 0 {
		return highlightMatches(item, r.m)
	}
	return item
}

// shortenText truncates text to fit within the given width, adding ellipsis.
func shortenText(text string, maxWidth int) string {
	if maxWidth <= 0 {
		return ""
	}
	if utf8.RuneCountInString(text) <= maxWidth {
		return text
	}
	runes := []rune(text)
	if len(runes) <= maxWidth {
		return text
	}
	return string(runes[:max(0, maxWidth-1)]) + "…"
}

// highlightMatches returns a highlighted version of the text based on fuzzy match.
func highlightMatches(text string, m fuzzy.Match) string {
	if m.Score == 0 {
		return text
	}

	var result strings.Builder
	matched := make(map[int]bool)
	for _, idx := range m.MatchedIndexes {
		matched[idx] = true
	}

	runes := []rune(text)
	for i, r := range runes {
		if matched[i] {
			result.WriteString("\033[1m")
			result.WriteRune(r)
			result.WriteString("\033[0m")
		} else {
			result.WriteRune(r)
		}
	}
	return result.String()
}

func shortDuration(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}