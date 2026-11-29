package openai

import (
	"math"

	"github.com/tidwall/gjson"
)

// ImageToolUsage is separate from the Responses base model usage. The official
// ToolUsage schema reports aggregated image calls; absent cache counts are unknown.
// https://github.com/openai/openai-python/blob/main/src/openai/types/responses/response.py
type ImageToolUsage struct {
	InputTokens       int  `json:"input_tokens"`
	OutputTokens      int  `json:"output_tokens"`
	ImageInputTokens  int  `json:"image_input_tokens"`
	ImageOutputTokens int  `json:"image_output_tokens"`
	CachedTokens      int  `json:"cached_tokens"`
	CachedImageTokens int  `json:"cached_image_tokens"`
	TotalsKnown       bool `json:"totals_known"`
	CacheKnown        bool `json:"cache_known"`
	CacheSplitKnown   bool `json:"cache_split_known"`
	OutputSplitKnown  bool `json:"output_split_known"`
}

func ParseImageToolUsage(value gjson.Result) *ImageToolUsage {
	if !value.IsObject() {
		return nil
	}
	read := func(v gjson.Result) (int, bool) {
		n := v.Float()
		if v.Type != gjson.Number || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 || n >= float64(math.MaxInt) || math.Trunc(n) != n {
			return 0, false
		}
		return int(n), true
	}
	u := &ImageToolUsage{}
	var inputOK, outputOK, imageOK, textOK bool
	u.InputTokens, inputOK = read(value.Get("input_tokens"))
	u.OutputTokens, outputOK = read(value.Get("output_tokens"))
	u.ImageInputTokens, imageOK = read(value.Get("input_tokens_details.image_tokens"))
	textInput, textOK := read(value.Get("input_tokens_details.text_tokens"))
	u.TotalsKnown = inputOK && outputOK && imageOK && textOK && u.ImageInputTokens <= u.InputTokens && textInput == u.InputTokens-u.ImageInputTokens
	u.ImageOutputTokens, imageOK = read(value.Get("output_tokens_details.image_tokens"))
	textOutput, textOK := read(value.Get("output_tokens_details.text_tokens"))
	u.OutputSplitKnown = imageOK && textOK && u.ImageOutputTokens <= u.OutputTokens && textOutput == u.OutputTokens-u.ImageOutputTokens
	u.CachedTokens, u.CacheKnown = read(value.Get("cached_tokens"))
	u.CacheKnown = u.CacheKnown && u.CachedTokens <= u.InputTokens
	u.CachedImageTokens, imageOK = read(value.Get("cached_tokens_details.cached_image_tokens"))
	textCached, textOK := read(value.Get("cached_tokens_details.cached_text_tokens"))
	u.CacheSplitKnown = u.CacheKnown && imageOK && textOK && u.CachedImageTokens <= min(u.CachedTokens, u.ImageInputTokens) && textCached == u.CachedTokens-u.CachedImageTokens && textCached <= u.InputTokens-u.ImageInputTokens
	if u.CacheKnown && u.CachedTokens == 0 {
		u.CacheSplitKnown = true
	}
	return u
}
