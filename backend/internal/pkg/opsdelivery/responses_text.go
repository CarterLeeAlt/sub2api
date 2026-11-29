package opsdelivery

import (
	"hash"
	"hash/fnv"
	"io"
	"strings"

	"github.com/tidwall/gjson"
)

// Track prefixes by output item and content part without retaining response text.
type responsesText struct {
	byIndex map[int64]*responsesTextItem
	byID    map[string]*responsesTextItem
	last    *responsesTextItem
	parts   int
}

type responsesTextItem struct {
	id       string
	index    int64
	hasIndex bool
	parts    map[responsesTextPart]*textPrefix
}

type responsesTextPart struct {
	index   int64
	refusal bool
}

type textPrefix struct {
	bytes int
	sum   hash.Hash64
}

const maxResponseTextParts = 2048

func (t *responsesText) item(index gjson.Result, id string) *responsesTextItem {
	item := t.byID[id]
	if index.Exists() {
		indexed := t.byIndex[index.Int()]
		if item != nil && indexed != nil && item != indexed {
			return nil
		}
		if item == nil {
			item = indexed
		}
	}
	// Some streams omit identifiers on individual events. Reuse the last item
	// only when the identifiers we do have agree.
	if item == nil && t.last != nil && t.last.matches(index, id) {
		item = t.last
	}
	if item == nil {
		item = &responsesTextItem{}
	}
	if !item.matches(index, id) {
		return nil
	}
	if t.byIndex == nil {
		t.byIndex = make(map[int64]*responsesTextItem)
		t.byID = make(map[string]*responsesTextItem)
	}
	if index.Exists() && !item.hasIndex {
		item.index, item.hasIndex = index.Int(), true
		t.byIndex[item.index] = item
	}
	if id != "" && item.id == "" {
		item.id = strings.Clone(id)
		t.byID[item.id] = item
	}
	t.last = item
	return item
}

func (item *responsesTextItem) matches(index gjson.Result, id string) bool {
	return (id == "" || item.id == "" || id == item.id) &&
		(!index.Exists() || !item.hasIndex || index.Int() == item.index)
}

func (b *Body) responsesPart(output gjson.Result, id string, part responsesTextPart, text, tokens gjson.Result, snapshot bool, count *Counts) {
	if text.Type != gjson.String || text.Str == "" && !snapshot {
		return
	}
	state := &b.responses
	if len(id) > 512 || len(state.byIndex)+len(state.byID) >= 2*maxResponseTextParts {
		b.missing("text_item_limit")
		return
	}
	item := state.item(output, id)
	if item == nil {
		b.missing("text_item_conflict")
		return
	}
	prefix := item.parts[part]
	if prefix == nil {
		if state.parts >= maxResponseTextParts {
			b.missing("text_part_limit")
			return
		}
		if item.parts == nil {
			item.parts = make(map[responsesTextPart]*textPrefix)
		}
		prefix = &textPrefix{sum: fnv.New64a()}
		item.parts[part] = prefix
		state.parts++
	}
	if snapshot && prefix.bytes > 0 {
		if len(text.Str) < prefix.bytes {
			b.missing("text_snapshot_mismatch")
			return
		}
		sum := fnv.New64a()
		_, _ = io.WriteString(sum, text.Str[:prefix.bytes])
		if sum.Sum64() != prefix.sum.Sum64() {
			b.missing("text_snapshot_mismatch")
			return
		}
		text.Str = text.Str[prefix.bytes:]
		if text.Str == "" {
			return
		}
		tokens = gjson.Result{}
	}
	_, _ = io.WriteString(prefix.sum, text.Str)
	prefix.bytes += len(text.Str)
	count.addText(text, tokens)
}

func (b *Body) responsesSnapshotPart(output gjson.Result, id string, index int64, part gjson.Result, count *Counts) {
	switch part.Get("type").String() {
	case "output_text":
		b.responsesPart(output, id, responsesTextPart{index: index}, part.Get("text"), part.Get("logprobs"), true, count)
	case "refusal":
		b.responsesPart(output, id, responsesTextPart{index: index, refusal: true}, part.Get("refusal"), gjson.Result{}, true, count)
	}
}

func (b *Body) responsesSnapshotItem(output gjson.Result, item gjson.Result, count *Counts) {
	if item.Get("type").String() != "message" {
		return
	}
	id := item.Get("id").String()
	for index, part := range item.Get("content").Array() {
		b.responsesSnapshotPart(output, id, int64(index), part, count)
	}
}
