package tui

import (
	"sync"

	"charm.land/glamour/v2"
	"charm.land/glamour/v2/ansi"
	lru "github.com/hashicorp/golang-lru/v2"
)

const maxGlamourRenderers = 8

var (
	glamourMu        sync.Mutex
	glamourRenderers = func() *lru.Cache[int, *glamour.TermRenderer] {
		c, _ := lru.New[int, *glamour.TermRenderer](maxGlamourRenderers)
		return c
	}()
)

// renderMarkdownMain 渲染助手 markdown 正文，按归一化宽度在有界 LRU 缓存中复用 glamour 渲染器。
func renderMarkdownMain(content string, w int) (string, error) {
	if w < 40 {
		w = 80
	}
	glamourMu.Lock()
	defer glamourMu.Unlock()
	r, ok := glamourRenderers.Get(w)
	if !ok || r == nil {
		var err error
		r, err = glamour.NewTermRenderer(
			glamour.WithStyles(markdownStyle()),
			glamour.WithWordWrap(w),
		)
		if err != nil {
			return "", err
		}
		glamourRenderers.Add(w, r)
	}
	return r.Render(content)
}

const (
	crushMargin     = 2
	crushListIndent = 2
)

func hexOf(c string) *string { return &c }

func markdownStyle() ansi.StyleConfig {
	return ansi.StyleConfig{
		Document: ansi.StyleBlock{
			StylePrimitive: ansi.StylePrimitive{Color: hexOf(hexFgBase)},
		},
		BlockQuote: ansi.StyleBlock{
			StylePrimitive: ansi.StylePrimitive{},
			Indent:         new(uint(crushMargin)),
			IndentToken:    new(string("│ ")),
		},
		List: ansi.StyleList{LevelIndent: crushListIndent},
		Heading: ansi.StyleBlock{
			StylePrimitive: ansi.StylePrimitive{
				BlockSuffix: "\n",
				Color:       hexOf(hexInfo),
				Bold:        new(bool(true)),
			},
		},
		H1: ansi.StyleBlock{
			StylePrimitive: ansi.StylePrimitive{
				Prefix: "# ",
				Color:  hexOf(hexPrimary),
				Bold:   new(bool(true)),
			},
		},
		H2: ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{Prefix: "## "}},
		H3: ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{Prefix: "### "}},
		H4: ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{Prefix: "#### "}},
		H5: ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{Prefix: "##### "}},
		H6: ansi.StyleBlock{
			StylePrimitive: ansi.StylePrimitive{
				Prefix: "###### ",
				Color:  hexOf(hexSuccessSubtle),
				Bold:   new(bool(false)),
			},
		},
		Strikethrough: ansi.StylePrimitive{CrossedOut: new(bool(true))},
		Emph:          ansi.StylePrimitive{Italic: new(bool(true))},
		Strong:        ansi.StylePrimitive{Bold: new(bool(true))},
		HorizontalRule: ansi.StylePrimitive{
			Color:  hexOf(hexRuleBorder),
			Format: "\n--------\n",
		},
		Item:        ansi.StylePrimitive{BlockPrefix: "• "},
		Enumeration: ansi.StylePrimitive{BlockPrefix: ". "},
		Task: ansi.StyleTask{
			StylePrimitive: ansi.StylePrimitive{},
			Ticked:         "[✓] ",
			Unticked:       "[ ] ",
		},
		Link:     ansi.StylePrimitive{Color: hexOf(hexInfo), Underline: new(bool(true))},
		LinkText: ansi.StylePrimitive{Color: hexOf(hexSuccessSubtle), Bold: new(bool(true))},
		Image:    ansi.StylePrimitive{Color: hexOf(hexSyntaxAccent), Underline: new(bool(true))},
		ImageText: ansi.StylePrimitive{
			Color:  hexOf(hexFgMuted),
			Format: "Image: {{.text}} →",
		},
		Code: ansi.StyleBlock{
			StylePrimitive: ansi.StylePrimitive{
				Prefix:          " ",
				Suffix:          " ",
				Color:           hexOf(hexError),
				BackgroundColor: hexOf(hexCodeInlineBg), // 纯中性灰，避免暗底终端泛蓝
			},
		},
		CodeBlock: ansi.StyleCodeBlock{
			StyleBlock: ansi.StyleBlock{
				StylePrimitive: ansi.StylePrimitive{Color: hexOf(hexRuleBorder)},
				Margin:         new(uint(crushMargin)),
			},
			Chroma: &ansi.Chroma{
				Text:            ansi.StylePrimitive{Color: hexOf(hexFgSubtle)},
				Error:           ansi.StylePrimitive{Color: hexOf(hexOnPrimary), BackgroundColor: hexOf(hexError)},
				Comment:         ansi.StylePrimitive{Color: hexOf(hexFgMostSubtle)},
				CommentPreproc:  ansi.StylePrimitive{Color: hexOf(hexSyntaxAccent)},
				Keyword:         ansi.StylePrimitive{Color: hexOf(hexInfo)},
				KeywordReserved: ansi.StylePrimitive{Color: hexOf(hexSyntaxReserve)},
				KeywordType:     ansi.StylePrimitive{Color: hexOf(hexSyntaxType)},
				Operator:        ansi.StylePrimitive{Color: hexOf(hexFgSubtle)},
				Punctuation:     ansi.StylePrimitive{Color: hexOf(hexSyntaxString)},
				Name:            ansi.StylePrimitive{Color: hexOf(hexFgSubtle)},
				NameBuiltin:     ansi.StylePrimitive{Color: hexOf(hexSyntaxAccent)},
				NameTag:         ansi.StylePrimitive{Color: hexOf(hexSyntaxAccent)},
				NameAttribute:   ansi.StylePrimitive{Color: hexOf(hexSyntaxType)},
				NameClass:       ansi.StylePrimitive{Color: hexOf(hexPrimary), Underline: new(bool(true)), Bold: new(bool(true))},
				NameDecorator:   ansi.StylePrimitive{Color: hexOf(hexWarning)},
				NameFunction:    ansi.StylePrimitive{Color: hexOf(hexSuccessSubtle)},
				LiteralNumber:   ansi.StylePrimitive{Color: hexOf(hexSuccess)},
				LiteralString:   ansi.StylePrimitive{Color: hexOf(hexSyntaxString)},
				Background:      ansi.StylePrimitive{BackgroundColor: hexOf(hexCodeBlockBg)},
			},
		},
		Table: ansi.StyleTable{
			StyleBlock: ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{}},
		},
		DefinitionDescription: ansi.StylePrimitive{BlockPrefix: "\n "},
	}
}
