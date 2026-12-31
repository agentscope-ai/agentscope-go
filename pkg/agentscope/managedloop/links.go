package managedloop

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/agentscope-ai/agentscope-go/v2/pkg/agentscope/message"
)

// Links to long content point into the log itself: the session, the entry and
// the number of the text inside it. An entry never changes, so such a link
// always names the same content, and it needs no second store.

const (
	linkScheme       = "managedloop:"
	linkSummaryRunes = 80
)

func linkURI(session string, seq uint64, part int) string {
	return linkScheme + url.PathEscape(session) + "/" + strconv.FormatUint(seq, 10) + "/" + strconv.Itoa(part)
}

func parseLink(uri string) (session string, seq uint64, part int, ok bool) {
	rest, ok := strings.CutPrefix(uri, linkScheme)
	if !ok {
		return "", 0, 0, false
	}
	f := strings.Split(rest, "/")
	if len(f) != 3 {
		return "", 0, 0, false
	}
	session, err := url.PathUnescape(f[0])
	if err != nil {
		return "", 0, 0, false
	}
	if seq, err = strconv.ParseUint(f[1], 10, 64); err != nil || seq == 0 {
		return "", 0, 0, false
	}
	if part, err = strconv.Atoi(f[2]); err != nil || part < 0 {
		return "", 0, 0, false
	}
	return session, seq, part, true
}

// mapTexts returns a copy of m in which fn replaced every text: text and
// thinking blocks, tool inputs and tool outputs. It numbers the texts in the
// order in which they appear, which is the last part of a link, and tells fn
// the type of the block that holds the text.
func mapTexts(m *message.Msg, fn func(part int, in message.ContentBlockType, text string) string) *message.Msg {
	cp := copyMsg(m)
	n := 0
	var in message.ContentBlockType
	next := func(text string) string {
		out := fn(n, in, text)
		n++
		return out
	}
	for i, b := range cp.Content {
		in = b.GetType()
		switch b := b.(type) {
		case message.TextBlock:
			b.Text = next(b.Text)
			cp.Content[i] = b
		case message.ThinkingBlock:
			b.Thinking = next(b.Thinking)
			cp.Content[i] = b
		case message.ToolCallBlock:
			b.Input = next(b.Input)
			cp.Content[i] = b
		case message.ToolResultBlock:
			switch out := b.Output.(type) {
			case string:
				b.Output = next(out)
			case []message.ContentBlock:
				blocks := make([]message.ContentBlock, len(out))
				for j, ob := range out {
					if tb, ok := ob.(message.TextBlock); ok {
						tb.Text = next(tb.Text)
						ob = tb
					}
					blocks[j] = ob
				}
				b.Output = blocks
			}
			cp.Content[i] = b
		}
	}
	return cp
}

// cut returns m with every text longer than limit bytes shortened, and a link
// to each full text.
func cut(session string, seq uint64, m *message.Msg, limit int) (*message.Msg, []Link) {
	var links []Link
	out := mapTexts(m, func(part int, _ message.ContentBlockType, text string) string {
		return cutText(session, seq, part, text, limit, &links)
	})
	return out, links
}

func cutText(session string, seq uint64, part int, text string, limit int, links *[]Link) string {
	if len(text) <= limit {
		return text
	}
	*links = append(*links, Link{
		URI: linkURI(session, seq, part), Summary: firstRunes(text, linkSummaryRunes), Size: int64(len(text)),
	})
	short := cutBytes(text, limit)
	return short + fmt.Sprintf("\n[cut: %d of %d bytes shown]", len(short), len(text))
}

// cutBytes returns at most n bytes of s and splits no rune.
func cutBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func firstRunes(s string, n int) string {
	i := 0
	for pos := range s {
		if i == n {
			return s[:pos] + "…"
		}
		i++
	}
	return s
}

// openLink reads the content behind a link from the log of the session. The
// link names its session, so a link of another session is refused even if
// this session has an entry with the same number.
func openLink(ctx context.Context, store Store, session, uri string) (io.ReadCloser, error) {
	missing := fmt.Errorf("managedloop: session %q has no link %q: %w", session, uri, ErrNotFound)
	of, seq, part, ok := parseLink(uri)
	if !ok || of != session {
		return nil, missing
	}
	lines, err := store.Read(ctx, session, seq-1, 1)
	if err != nil {
		return nil, err
	}
	if len(lines) == 0 {
		return nil, missing
	}
	recs, err := decode(lines, seq-1)
	if err != nil {
		return nil, err
	}
	if recs[0].Msg == nil {
		return nil, missing
	}
	var text *string
	mapTexts(recs[0].Msg, func(n int, _ message.ContentBlockType, s string) string {
		if n == part {
			text = &s
		}
		return s
	})
	if text == nil {
		return nil, missing
	}
	return io.NopCloser(strings.NewReader(*text)), nil
}
