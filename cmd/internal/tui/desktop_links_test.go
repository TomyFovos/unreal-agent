package tui

import (
	"strings"
	"testing"

	"github.com/rivo/uniseg"
)

const testIssueLink = "https://github.com/org/repo/issues/42"
const testPRLink = "https://github.com/org/repo/pull/73#files"

func TestDesktopLinkJapaneseURL(t *testing.T) {
	const body = "Issue：" + testIssueLink + "。修正は「" + testPRLink + "」です。"
	for _, role := range []string{"you", "agent"} {
		lines := entryBody(Entry{Role: role, Text: body}, 300, Theme{Hyperlinks: true})
		if len(lines) != 1 || lines[0].text.plain() != body {
			t.Fatal("changed visible text", role)
		}
		marked := lines[0].text.paint(Theme{Hyperlinks: true})
		assertOwnedLinks(t, marked)
		links := linkOSC.FindAllStringSubmatch(marked, -1)
		if len(links) != 4 || links[0][1] != testIssueLink || links[2][1] != testPRLink {
			t.Fatalf("%s %q", role, marked)
		}
	}
}

func TestDesktopLinkFrameAndOverlay(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	s.Entries = []Entry{{Role: "agent", Text: "対応した [PR #73](" + testPRLink + ")"}}
	s.Version, u.Viewer.Version = 1, 1
	u.cache = &bodyCache{}
	u.Theme = Theme{Hyperlinks: true}
	for _, view := range []ViewMode{ViewChat, ViewSplit} {
		u.View = view
		for _, width := range []int{160, 80, 120, 39, 200} {
			f := RenderFrame(s, u, width, 24)
			if len(f.links) == 0 {
				t.Fatalf("no visible links in %s %d: %q", view, width, f.Lines)
			}
			y := f.ConversationY + 1
			before, _, ok := strings.Cut(visibleLinkText(f.Lines[y-1]), "PR #73")
			if !ok {
				t.Fatalf("missing label, %q", f.Lines[y-1])
			}
			x := uniseg.StringWidth(before) + 1
			click := Key{Name: "workclick", MouseX: x, MouseY: y}
			for _, delta := range []int{0, 5} {
				k := click
				k.MouseX += delta
				if got := u.linkClick(f, k); got != testPRLink {
					t.Fatalf("link at %d,%d: %q", k.MouseX, y, got)
				}
			}
			for _, k := range []Key{
				{Name: "workclick", MouseX: x, MouseY: y, Paste: true},
				{Name: "workclick", MouseX: x - 1, MouseY: y},
				{Name: "workclick", MouseX: x + 6, MouseY: y},
				{Name: "workclick", MouseX: x, MouseY: f.ConversationY},
				{Name: "workclick", MouseX: f.ConversationX + f.ConversationWidth + 4, MouseY: y},
				{Name: "wheelup", MouseX: x, MouseY: y},
			} {
				if got := u.linkClick(f, k); got != "" {
					t.Fatalf("unexpected open for %+v: %s", k, got)
				}
			}
			for _, overlay := range []UIState{{Secret: true}, {Picker: &Picker{Kind: "permission-once"}}, {Sheet: &Sheet{}}, {analysis: &analysisScreen{}}, {MenuOptions: []commandCandidate{{}}}} {
				if got := overlay.linkClick(f, click); got != "" {
					t.Fatal("click through modal")
				}
			}
			u.Input = "draft"
			typed := RenderFrame(s, u, width, 24)
			if u.linkClick(typed, click) != testPRLink {
				t.Fatal("composer-only repaint lost links")
			}
			u.Input = ""
		}
	}
}

func TestDesktopLinkScrollAndFallback(t *testing.T) {
	s, u := idleSnapshot(), plainUI()
	u.cache = &bodyCache{}
	s.Version, u.Viewer.Version = 1, 1
	u.View = ViewChat
	u.Theme = Theme{Hyperlinks: true}
	s.Entries = []Entry{{Role: "agent", Text: "[Issue](" + testIssueLink + ")\n" + strings.Repeat("x\n", 40) + testPRLink}}
	bottom := RenderFrame(s, u, 32, 18)
	u.Scroll = bottom.ScrollMax
	top := RenderFrame(s, u, 32, 18)
	if len(bottom.links) < 2 || len(top.links) == 0 {
		t.Fatalf("expected wrapped link on bottom and issue on top %v %v", bottom.links, top.links)
	}
	for _, tc := range []struct {
		f    Frame
		want string
	}{{bottom, testPRLink}, {top, testIssueLink}} {
		for _, hit := range tc.f.links {
			for _, x := range []int{hit.left, hit.right - 1} {
				if got := u.linkClick(tc.f, Key{Name: "workclick", MouseY: hit.y, MouseX: x}); got != tc.want {
					t.Fatalf("after scroll, got %q", got)
				}
			}
		}
	}
	for _, theme := range []Theme{{}, {Plain: true, Hyperlinks: true}} {
		u.Theme = theme
		f := RenderFrame(s, u, 120, 24)
		if len(f.links) != 0 || !strings.Contains(frameText(f), testIssueLink) {
			t.Fatal("unavailable terminal lost fallback")
		}
	}
	u.Theme = Theme{Hyperlinks: true}
	s.Version++
	s.Entries = []Entry{{Role: "agent", Text: "[local](file:///tmp/data) and `" + testPRLink + "` and #42"}, {Role: "agent", Text: testIssueLink, UnsafeLinks: true}}
	if got := RenderFrame(s, u, 160, 24).links; len(got) != 0 {
		t.Fatal("untrusted links", got)
	}
}
