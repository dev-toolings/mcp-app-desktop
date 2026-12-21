package ax

import (
	"fmt"
	"hash/fnv"
	"strconv"
	"strings"

	"github.com/dev-toolings/mcp-app-desktop/internal/engine"
)

type rect struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
	W float64 `json:"w"`
	H float64 `json:"h"`
}

func (r rect) center() (float64, float64) { return r.X + r.W/2, r.Y + r.H/2 }

// rawNode is one element as the helper reports it (short keys: a snapshot
// may hold thousands).
type rawNode struct {
	El          int      `json:"el"`
	Parent      int      `json:"p"`
	Role        string   `json:"r"`
	Subrole     string   `json:"sr"`
	Title       string   `json:"t"`
	Desc        string   `json:"ds"`
	Value       string   `json:"v"`
	Num         *float64 `json:"num"`
	DOMID       string   `json:"dom"`
	ID          string   `json:"id"`
	Placeholder string   `json:"ph"`
	Help        string   `json:"h"`
	URL         string   `json:"u"`
	Off         bool     `json:"off"`
	Focused     bool     `json:"f"`
	Selected    bool     `json:"s"`
	Option      bool     `json:"opt"`
	Box         *rect    `json:"b"`
}

type rawWindow struct {
	WID       int    `json:"wid"`
	Title     string `json:"title"`
	Minimized bool   `json:"minimized"`
	Frame     *rect  `json:"frame"`
}

type rawSnapshot struct {
	Window    rawWindow `json:"window"`
	Nodes     []rawNode `json:"nodes"`
	Truncated bool      `json:"truncated"`
}

// node is an element in the vocabulary of the other backends (ARIA roles).
type node struct {
	rawNode
	role     string
	name     string
	value    string
	level    int
	checked  *bool
	titleBar bool // the window's own close, minimise and zoom buttons
	children []int
}

type tree struct {
	win       rawWindow
	nodes     []node
	truncated bool
}

var roles = map[string]string{
	"AXButton": "button", "AXMenuButton": "button", "AXLink": "link", "AXTextField": "textbox", "AXTextArea": "textbox",
	"AXCheckBox": "checkbox", "AXRadioButton": "radio", "AXComboBox": "combobox", "AXMenuItem": "menuitem",
	"AXMenuBarItem": "menuitem", "AXMenu": "menu", "AXMenuBar": "menubar", "AXStaticText": "StaticText",
	"AXHeading": "heading", "AXImage": "img", "AXList": "list", "AXOutline": "tree", "AXTable": "table", "AXRow": "row",
	"AXCell": "cell", "AXSheet": "dialog", "AXSlider": "slider", "AXIncrementor": "spinbutton", "AXTabGroup": "tablist",
	"AXRadioGroup": "radiogroup", "AXProgressIndicator": "progressbar", "AXToolbar": "toolbar",
	"AXDisclosureTriangle": "button", "AXWindow": "window", "AXWebArea": "document",
}

// subroles carry the real meaning of a generic role.
var subroles = map[string]string{
	"AXSearchField": "searchbox", "AXSwitch": "switch", "AXToggleButton": "button", "AXToggle": "button",
	"AXTabButton": "tab", "AXOutlineRow": "treeitem", "AXTabPanel": "tabpanel",
	"AXApplicationDialog": "dialog", "AXApplicationAlertDialog": "alertdialog", "AXApplicationAlert": "alert",
	"AXApplicationStatus": "status", "AXApplicationGroup": "group",
	"AXLandmarkNavigation": "navigation", "AXLandmarkMain": "main", "AXLandmarkBanner": "banner",
	"AXLandmarkComplementary": "complementary", "AXLandmarkContentInfo": "contentinfo",
	"AXLandmarkSearch": "search", "AXLandmarkForm": "form", "AXLandmarkRegion": "region",
}

var titleBarButtons = map[string]string{
	"AXCloseButton": "close window", "AXMinimizeButton": "minimize window",
	"AXZoomButton": "zoom window", "AXFullScreenButton": "full screen",
}

func roleOf(r *rawNode) string {
	if r.Option {
		return "option"
	}
	if s, ok := subroles[r.Subrole]; ok && r.Role != "AXWindow" {
		return s
	}
	if r.Role == "AXPopUpButton" {
		// Chromium uses it for a <select>, which has a value, and for a button
		// that opens a menu, which has none.
		if r.Value != "" {
			return "combobox"
		}
		return "button"
	}
	if s, ok := roles[r.Role]; ok {
		return s
	}
	return strings.ToLower(strings.TrimPrefix(r.Role, "AX"))
}

func newTree(raw *rawSnapshot) *tree {
	t := &tree{win: raw.Window, nodes: make([]node, len(raw.Nodes)), truncated: raw.Truncated}
	for i := range raw.Nodes {
		n := &t.nodes[i]
		n.rawNode = raw.Nodes[i]
		n.role = roleOf(&n.rawNode)
		if n.Parent >= 0 && n.Parent < i {
			t.nodes[n.Parent].children = append(t.nodes[n.Parent].children, i)
		}
		n.name = firstNonEmpty(n.Title, n.Desc)
		switch n.role {
		case "StaticText", "option":
			n.name = firstNonEmpty(n.Value, n.name)
		case "menuitem":
			n.name = firstNonEmpty(n.name, n.Value)
		case "textbox", "searchbox", "combobox":
			n.name = firstNonEmpty(n.name, n.Placeholder)
			n.value = n.Value
		case "slider", "spinbutton", "progressbar":
			n.value = n.Value
			if n.Num != nil {
				n.value = strconv.FormatFloat(*n.Num, 'f', -1, 64)
			}
		case "heading":
			if n.Num != nil {
				n.level = int(*n.Num)
			}
		}
		if n.Num != nil && (n.role == "checkbox" || n.role == "radio" || n.role == "switch" || n.Subrole == "AXToggleButton" || n.Subrole == "AXToggle") {
			on := *n.Num != 0
			n.checked = &on
		}
		if label, ok := titleBarButtons[n.Subrole]; ok {
			n.titleBar, n.name = true, label
		}
	}
	for i := range t.nodes {
		n := &t.nodes[i]
		if n.name == "" && (engine.IsInteractiveRole(n.role) || n.role == "heading") {
			n.name = firstNonEmpty(strings.TrimSpace(t.text(i)), n.Help)
		}
	}
	return t
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// text joins the static text under a node.
func (t *tree) text(i int) string {
	var parts []string
	var walk func(int)
	walk = func(i int) {
		if n := &t.nodes[i]; n.role == "StaticText" {
			parts = append(parts, n.name)
			return
		}
		for _, c := range t.nodes[i].children {
			walk(c)
		}
	}
	walk(i)
	return strings.Join(parts, " ")
}

// document is the first web page of the window, nil in a native one.
func (t *tree) document() *node {
	for i := range t.nodes {
		if t.nodes[i].Role == "AXWebArea" {
			return &t.nodes[i]
		}
	}
	return nil
}

func (t *tree) byElement(el int) (int, bool) {
	for i := range t.nodes {
		if t.nodes[i].El == el {
			return i, true
		}
	}
	return 0, false
}

func (n *node) visible() bool { return n.Box != nil && n.Box.W > 0 && n.Box.H > 0 }

// signature changes with anything a reader of the window would notice.
func (t *tree) signature() uint64 {
	h := fnv.New64a()
	for i := range t.nodes {
		n := &t.nodes[i]
		fmt.Fprintf(h, "%d|%s|%s|%s|%t|%t|%t|", n.El, n.role, n.name, n.Value, n.Off, n.Selected, n.Focused)
		if n.Num != nil {
			fmt.Fprintf(h, "%g|", *n.Num)
		}
		if n.Box != nil {
			fmt.Fprintf(h, "%g,%g,%g,%g", n.Box.X-t.origin().X, n.Box.Y-t.origin().Y, n.Box.W, n.Box.H)
		}
	}
	return h.Sum64()
}

// origin is the window's top-left corner on screen (zero when unknown).
func (t *tree) origin() rect {
	if t.win.Frame == nil {
		return rect{}
	}
	return *t.win.Frame
}

// extract renders the tree under root at a level, like the other backends:
// kept nodes nest, the rest hands its children up. ref names an element.
func (t *tree) extract(level engine.ExtractLevel, root int, ref func(el int) string) *engine.ExtractionResult {
	res := &engine.ExtractionResult{Refs: map[string]engine.ExtractedNode{}}
	res.Stats.TotalNodes = len(t.nodes)
	var walk func(i int, within string) []engine.ExtractedNode
	walk = func(i int, within string) []engine.ExtractedNode {
		n := &t.nodes[i]
		if n.Role == "AXListMarker" || (n.titleBar && level != engine.LevelFull) {
			return nil
		}
		interactive := engine.IsInteractiveRole(n.role)
		keep := engine.RoleAtLevel(n.role, level) && (n.name != "" || interactive || engine.RoleAtLevel(n.role, engine.LevelSkeleton))
		if n.role == "StaticText" && (strings.TrimSpace(n.name) == "" || strings.Contains(within, strings.TrimSpace(n.name))) {
			keep = false // already said by the control or heading around it
		}
		if keep && (interactive || n.role == "heading") {
			within = n.name + "\n" + n.value
		}
		var children []engine.ExtractedNode
		for _, c := range n.children {
			if n.role == "combobox" && t.nodes[c].Role == "AXMenuItem" {
				continue // a closed <select> holds its current option: its value says it
			}
			children = append(children, walk(c, within)...)
		}
		if !keep {
			return children
		}
		out := engine.ExtractedNode{Role: n.role, Name: n.name, Value: n.value, Level: n.level, Checked: n.checked, Disabled: n.Off, Children: children}
		if n.role == "link" {
			out.Href = n.URL
		}
		res.Stats.FilteredNodes++
		if interactive {
			res.Stats.InteractiveCount++
			out.Ref = ref(n.El)
			res.Refs[out.Ref] = out
		}
		return []engine.ExtractedNode{out}
	}
	res.Nodes = walk(root, "")
	return res
}

// ---------------------------------------------------------------- targets

// target is a parsed element target.
type target struct {
	text string // as given, for messages
	el   int    // a ref
	id   string // #id
	loc  *engine.Locator
}

// labelled are the roles getByLabel reaches.
var labelled = map[string]bool{"textbox": true, "searchbox": true, "combobox": true, "checkbox": true, "radio": true, "switch": true, "slider": true, "spinbutton": true, "listbox": true}

func normal(s string) string { return strings.Join(strings.Fields(s), " ") }

func matches(got, want string, l *engine.Locator) bool {
	switch {
	case l.Pattern != nil:
		return l.Pattern.Match(got)
	case l.Exact:
		return normal(got) == normal(want)
	}
	return strings.Contains(strings.ToLower(normal(got)), strings.ToLower(normal(want)))
}

func sameRole(n *node, want string) bool {
	switch want {
	case "image":
		want = "img"
	case "text", "statictext":
		want = "StaticText"
	case "listbox":
		return n.role == "list" && n.Subrole == ""
	}
	return n.role == want
}

// find returns the indexes of the nodes a target designates.
func (t *tree) find(tg *target) []int {
	var out []int
	if tg.loc == nil {
		for i := range t.nodes {
			if n := &t.nodes[i]; (tg.id != "" && (n.DOMID == tg.id || n.ID == tg.id)) || (tg.id == "" && n.El == tg.el) {
				out = append(out, i)
			}
		}
		return out
	}
	l := tg.loc
	if l.Text == "" {
		role, name := engine.CanonicalRole(l.Role), l.Name
		if l.Label != "" {
			name = l.Label
		}
		for i := range t.nodes {
			n := &t.nodes[i]
			if n.titleBar || (l.Label != "" && !labelled[n.role]) || (l.Label == "" && !sameRole(n, role)) {
				continue
			}
			if (name == "" && l.Pattern == nil) || matches(n.name, name, l) {
				out = append(out, i)
			}
		}
		return out
	}
	// getByText: the control whose text it is, else the innermost text.
	var walk func(i int) bool
	walk = func(i int) bool {
		n := &t.nodes[i]
		if n.titleBar || n.Role == "AXListMarker" {
			return false
		}
		named := n.role == "StaticText" || n.role == "heading" || engine.IsInteractiveRole(n.role)
		hit := named && matches(n.name, l.Text, l)
		if hit && engine.IsInteractiveRole(n.role) && !labelled[n.role] {
			out = append(out, i)
			return true
		}
		inside := false
		for _, c := range n.children {
			inside = walk(c) || inside
		}
		if hit && !inside && !labelled[n.role] {
			out = append(out, i)
			return true
		}
		return inside
	}
	if len(t.nodes) > 0 {
		walk(0)
	}
	return out
}

// contains tells whether the window shows text, even split across elements.
func (t *tree) contains(text string) bool {
	want := strings.ToLower(normal(text))
	var spaced, joined strings.Builder
	for i := range t.nodes {
		n := &t.nodes[i]
		if n.titleBar || !n.visible() {
			continue
		}
		if strings.Contains(strings.ToLower(normal(n.name)), want) || strings.Contains(strings.ToLower(normal(n.value)), want) {
			return true
		}
		if n.role == "StaticText" {
			spaced.WriteString(n.name + " ")
			joined.WriteString(n.name)
		}
	}
	return strings.Contains(strings.ToLower(normal(spaced.String())), want) || strings.Contains(strings.ToLower(normal(joined.String())), want)
}
