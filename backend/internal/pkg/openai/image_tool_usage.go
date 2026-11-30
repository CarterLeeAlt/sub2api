package openai

import (
	"encoding/json"
	"math"
	"reflect"
	"strings"

	"github.com/tidwall/gjson"
)

// ImageToolUsage is separate from the Responses base model usage. The official
// ToolUsage schema reports aggregated image calls; absent cache counts are unknown.
// https://github.com/openai/openai-python/blob/main/src/openai/types/responses/response.py
type ImageToolUsage struct {
	TotalTokens       int  `json:"total_tokens"`
	InputTokens       int  `json:"input_tokens"`
	TextInputTokens   int  `json:"text_input_tokens"`
	OutputTokens      int  `json:"output_tokens"`
	TextOutputTokens  int  `json:"text_output_tokens"`
	ImageInputTokens  int  `json:"image_input_tokens"`
	ImageOutputTokens int  `json:"image_output_tokens"`
	CachedTokens      int  `json:"cached_tokens"`
	CachedTextTokens  int  `json:"cached_text_tokens"`
	CachedImageTokens int  `json:"cached_image_tokens"`
	TotalsKnown       bool `json:"totals_known"`
	CacheKnown        bool `json:"cache_known"`
	CacheSplitKnown   bool `json:"cache_split_known"`
	OutputSplitKnown  bool `json:"output_split_known"`
	// Fields retains missing, invalid and conflicting evidence independently of
	// valid zero counts. Derived fields are uniquely determined by reported totals.
	Fields map[string]string `json:"fields"`
}

func (u *ImageToolUsage) Known(field string) bool {
	return u.Fields[field] == "reported" || u.Fields[field] == "derived"
}

func (u *ImageToolUsage) counts() map[string]*int {
	return map[string]*int{
		"input_tokens": &u.InputTokens, "input_tokens_details.text_tokens": &u.TextInputTokens, "input_tokens_details.image_tokens": &u.ImageInputTokens,
		"output_tokens": &u.OutputTokens, "output_tokens_details.text_tokens": &u.TextOutputTokens, "output_tokens_details.image_tokens": &u.ImageOutputTokens,
		"cached_tokens": &u.CachedTokens, "cached_tokens_details.cached_text_tokens": &u.CachedTextTokens, "cached_tokens_details.cached_image_tokens": &u.CachedImageTokens,
		"total_tokens": &u.TotalTokens,
	}
}

// ValidEvidence validates imported frozen metadata with the same parser used at
// ingress. Claims of derivation or completeness cannot override the raw counts.
func (u *ImageToolUsage) ValidEvidence() bool {
	counts := u.counts()
	if len(u.Fields) != len(counts) {
		return false
	}
	raw := map[string]any{}
	for name, count := range counts {
		var value any
		switch u.Fields[name] {
		case "reported", "inconsistent":
			value = *count
		case "invalid":
			value = nil
		case "missing", "derived":
			continue
		default:
			return false
		}
		parts := strings.Split(name, ".")
		parent := raw
		for _, part := range parts[:len(parts)-1] {
			if parent[part] == nil {
				parent[part] = map[string]any{}
			}
			child, ok := parent[part].(map[string]any)
			if !ok {
				return false
			}
			parent = child
		}
		parent[parts[len(parts)-1]] = value
	}
	body, err := json.Marshal(raw)
	return err == nil && reflect.DeepEqual(u, ParseImageToolUsage(gjson.ParseBytes(body)))
}

func ParseImageToolUsage(value gjson.Result) *ImageToolUsage {
	if !value.IsObject() {
		return nil
	}
	u := &ImageToolUsage{Fields: make(map[string]string)}
	counts := u.counts()
	for name, target := range counts {
		field := value.Get(name)
		if !field.Exists() {
			u.Fields[name] = "missing"
			continue
		}
		n := field.Float()
		if field.Type != gjson.Number || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 || n >= float64(math.MaxInt) || math.Trunc(n) != n {
			u.Fields[name] = "invalid"
			continue
		}
		*target, u.Fields[name] = int(n), "reported"
	}
	conflict := func(names ...string) {
		for _, name := range names {
			if u.Known(name) {
				u.Fields[name] = "inconsistent"
			}
		}
	}
	split := func(totalName, textName, imageName string) {
		if !u.Known(totalName) {
			return
		}
		n := *counts[totalName]
		if (u.Known(textName) && *counts[textName] > n) || (u.Known(imageName) && *counts[imageName] > n) ||
			(u.Known(textName) && u.Known(imageName) && *counts[textName] != n-*counts[imageName]) {
			conflict(totalName, textName, imageName)
			return
		}
		if u.Fields[textName] == "missing" && (u.Known(imageName) || n == 0) {
			*counts[textName], u.Fields[textName] = n-*counts[imageName], "derived"
		}
		if u.Fields[imageName] == "missing" && (u.Known(textName) || n == 0) {
			*counts[imageName], u.Fields[imageName] = n-*counts[textName], "derived"
		}
	}
	split("input_tokens", "input_tokens_details.text_tokens", "input_tokens_details.image_tokens")
	split("output_tokens", "output_tokens_details.text_tokens", "output_tokens_details.image_tokens")
	split("cached_tokens", "cached_tokens_details.cached_text_tokens", "cached_tokens_details.cached_image_tokens")
	if u.Known("total_tokens") && u.Known("input_tokens") && u.Known("output_tokens") && (u.InputTokens > u.TotalTokens || u.OutputTokens != u.TotalTokens-u.InputTokens) {
		conflict("total_tokens", "input_tokens", "input_tokens_details.text_tokens", "input_tokens_details.image_tokens", "output_tokens", "output_tokens_details.text_tokens", "output_tokens_details.image_tokens")
	}
	for _, pair := range [][2]string{{"cached_tokens", "input_tokens"}, {"cached_tokens_details.cached_text_tokens", "input_tokens_details.text_tokens"}, {"cached_tokens_details.cached_image_tokens", "input_tokens_details.image_tokens"}} {
		if u.Known(pair[0]) && u.Known(pair[1]) && *counts[pair[0]] > *counts[pair[1]] {
			conflict("cached_tokens", "cached_tokens_details.cached_text_tokens", "cached_tokens_details.cached_image_tokens")
		}
	}
	u.TotalsKnown = u.Known("input_tokens") && u.Known("output_tokens") && u.Known("input_tokens_details.text_tokens") && u.Known("input_tokens_details.image_tokens")
	u.OutputSplitKnown = u.Known("output_tokens") && u.Known("output_tokens_details.text_tokens") && u.Known("output_tokens_details.image_tokens")
	u.CacheKnown = u.Known("cached_tokens") && u.Known("input_tokens")
	u.CacheSplitKnown = u.CacheKnown && u.Known("cached_tokens_details.cached_text_tokens") && u.Known("cached_tokens_details.cached_image_tokens")
	return u
}
