package dialog

import (
	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/crush/internal/search"
	"github.com/charmbracelet/crush/internal/ui/common"
	"github.com/charmbracelet/crush/internal/ui/list"
	"github.com/charmbracelet/crush/internal/ui/styles"
	uv "github.com/charmbracelet/ultraviolet"
)

const (
	// SearchProviderID is the identifier for the search provider dialog.
	SearchProviderID              = "search_provider"
	searchProviderDialogMaxWidth  = 50
	searchProviderDialogMinHeight = 8
	searchProviderDialogMaxHeight = 16
)

// searchProviderLabels maps provider identifiers to their display names.
var searchProviderLabels = map[string]string{
	"duckduckgo":   "DuckDuckGo",
	"deepseek":     "DeepSeek",
	"deepseek_api": "DeepSeek Search API",
	"bing":         "Bing",
}

// SearchProviderLabel returns the display label for a search provider
// identifier.
func SearchProviderLabel(name string) (string, bool) {
	label, ok := searchProviderLabels[name]
	return label, ok
}

// SearchProvider represents a dialog for selecting the web search provider.
type SearchProvider struct {
	com   *common.Common
	help  help.Model
	list  *list.FilterableList
	input textinput.Model

	keyMap struct {
		Select   key.Binding
		Next     key.Binding
		Previous key.Binding
		UpDown   key.Binding
		Close    key.Binding
	}
}

// SearchProviderItem represents a search provider list item.
type SearchProviderItem struct {
	pickerRow

	name      string
	title     string
	isCurrent bool
	t         *styles.Styles
}

var (
	_ Dialog   = (*SearchProvider)(nil)
	_ ListItem = (*SearchProviderItem)(nil)
)

// NewSearchProvider creates a new search provider dialog.
func NewSearchProvider(com *common.Common) (*SearchProvider, error) {
	s := &SearchProvider{com: com}

	help := help.New()
	help.Styles = com.Styles.DialogHelpStyles()
	s.help = help

	s.list = list.NewFilterableList()
	s.list.Focus()

	s.input = textinput.New()
	s.input.SetVirtualCursor(false)
	s.input.Placeholder = "Type to filter"
	s.input.SetStyles(com.Styles.TextInput)
	s.input.Focus()

	s.keyMap.Select = key.NewBinding(
		key.WithKeys("enter", "ctrl+y"),
		key.WithHelp("enter", "confirm"),
	)
	s.keyMap.Next = key.NewBinding(
		key.WithKeys("down", "ctrl+n"),
		key.WithHelp("↓", "next item"),
	)
	s.keyMap.Previous = key.NewBinding(
		key.WithKeys("up", "ctrl+p"),
		key.WithHelp("↑", "previous item"),
	)
	s.keyMap.UpDown = key.NewBinding(
		key.WithKeys("up", "down"),
		key.WithHelp("↑/↓", "choose"),
	)
	s.keyMap.Close = CloseKey

	if err := s.setSearchProviderItems(); err != nil {
		return nil, err
	}

	return s, nil
}

// ID implements Dialog.
func (s *SearchProvider) ID() string {
	return SearchProviderID
}

// HandleMsg implements [Dialog].
func (s *SearchProvider) HandleMsg(msg tea.Msg) Action {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch {
		case key.Matches(msg, s.keyMap.Close):
			return ActionClose{}
		case key.Matches(msg, s.keyMap.Previous):
			s.list.Focus()
			if s.list.IsSelectedFirst() {
				s.list.SelectLast()
				s.list.ScrollToBottom()
				break
			}
			s.list.SelectPrev()
			s.list.ScrollToSelected()
		case key.Matches(msg, s.keyMap.Next):
			s.list.Focus()
			if s.list.IsSelectedLast() {
				s.list.SelectFirst()
				s.list.ScrollToTop()
				break
			}
			s.list.SelectNext()
			s.list.ScrollToSelected()
		case key.Matches(msg, s.keyMap.Select):
			selectedItem := s.list.SelectedItem()
			if selectedItem == nil {
				break
			}
			item, ok := selectedItem.(*SearchProviderItem)
			if !ok {
				break
			}
			return ActionSelectSearchProvider{Provider: item.name}
		default:
			prevValue := s.input.Value()
			var cmd tea.Cmd
			s.input, cmd = s.input.Update(msg)
			value := s.input.Value()
			if value != prevValue {
				s.list.SetFilter(value)
				s.list.ScrollToTop()
				s.list.SetSelected(0)
			}
			return ActionCmd{cmd}
		}
	}
	return nil
}

// Cursor returns the cursor position relative to the dialog.
func (s *SearchProvider) Cursor() *tea.Cursor {
	return InputCursor(s.com.Styles, s.input.Cursor())
}

// Draw implements [Dialog].
func (s *SearchProvider) Draw(scr uv.Screen, area uv.Rectangle) *tea.Cursor {
	t := s.com.Styles
	f := newPickerFrame(t, area, searchProviderDialogMaxWidth, searchProviderDialogMaxHeight, &s.input, &s.help, s)
	f.Title = "Select Search Provider"
	f.addInput()

	visibleCount := len(s.list.FilteredItems())
	if s.list.Height() >= visibleCount {
		s.list.ScrollToTop()
	} else {
		s.list.ScrollToSelected()
	}
	f.addList(s.list, visibleCount == 0, emptyNoMatches, nil)

	view := f.Render()
	cur := s.Cursor()
	DrawCenterCursor(scr, area, view, cur)
	return cur
}

// ShortHelp implements [help.KeyMap].
func (s *SearchProvider) ShortHelp() []key.Binding {
	return []key.Binding{
		s.keyMap.UpDown,
		s.keyMap.Select,
		s.keyMap.Close,
	}
}

// FullHelp implements [help.KeyMap].
func (s *SearchProvider) FullHelp() [][]key.Binding {
	m := [][]key.Binding{}
	slice := []key.Binding{
		s.keyMap.Select,
		s.keyMap.Next,
		s.keyMap.Previous,
		s.keyMap.Close,
	}
	for i := 0; i < len(slice); i += 4 {
		end := min(i+4, len(slice))
		m = append(m, slice[i:end])
	}
	return m
}

// setSearchProviderItems populates the list with the registered providers.
func (s *SearchProvider) setSearchProviderItems() error {
	cfg := s.com.Config()
	current := search.DefaultProvider
	if cfg != nil && cfg.Options != nil && cfg.Options.SearchProvider != "" {
		current = cfg.Options.SearchProvider
	}

	names := search.Names()
	items := make([]list.FilterableItem, 0, len(names))
	selectedIndex := 0
	for i, name := range names {
		title := searchProviderLabels[name]
		if title == "" {
			title = name
		}
		item := &SearchProviderItem{
			pickerRow: newPickerRow(),
			name:      name,
			title:     title,
			isCurrent: name == current,
			t:         s.com.Styles,
		}
		items = append(items, item)
		if name == current {
			selectedIndex = i
		}
	}

	s.list.SetItems(items...)
	s.list.SetSelected(selectedIndex)
	s.list.ScrollToSelected()
	return nil
}

// Filter returns the filter value for the search provider item.
func (s *SearchProviderItem) Filter() string {
	return s.title
}

// ID returns the unique identifier for the search provider.
func (s *SearchProviderItem) ID() string {
	return s.name
}

// Render returns the string representation of the search provider item.
func (s *SearchProviderItem) Render(width int) string {
	info := ""
	if s.isCurrent {
		info = "current"
	}
	return s.render(defaultListItemStyles(s.t), s.title, info, width)
}
