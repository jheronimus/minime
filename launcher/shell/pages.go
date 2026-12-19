// pages.go is the navigation stack shared by the menu and the game editor: one
// Page is on screen and the pages that opened it are pushed for B to unwind.
package shell

// stack is the navigation stack over a set of Pages.
type stack struct {
	pages []Page
	stack []int
	page  int
}

// newStack builds one Page per title, all cursors at the top.
func newStack(titles ...string) stack {
	p := stack{pages: make([]Page, len(titles))}
	for i, title := range titles {
		p.pages[i] = Page{title: title}
	}
	return p
}

// Cur returns the page on screen.
func (p *stack) Cur() *Page { return &p.pages[p.page] }

// Enter pushes the current page and switches to n.
func (p *stack) Enter(n int) {
	p.stack = append(p.stack, p.page)
	p.page = n
}

// Back pops to the page that opened the current one, or to fallback at the top.
func (p *stack) Back(fallback int) {
	if n := len(p.stack); n > 0 {
		p.page = p.stack[n-1]
		p.stack = p.stack[:n-1]
		return
	}
	p.page = fallback
}

// ResetAll returns to root with every cursor at the top.
func (p *stack) ResetAll(root int) {
	p.stack = p.stack[:0]
	p.page = root
	for i := range p.pages {
		p.pages[i].Reset()
	}
}
