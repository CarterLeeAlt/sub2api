package openai

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestImageToolUsageFieldEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, cache, state string
		known              bool
	}{
		{"missing", "", "missing", false},
		{"zero", `,"cached_tokens":0`, "reported", true},
		{"null", `,"cached_tokens":null`, "invalid", false},
		{"negative", `,"cached_tokens":-1`, "invalid", false},
		{"fractional", `,"cached_tokens":0.5`, "invalid", false},
		{"string", `,"cached_tokens":"0"`, "invalid", false},
		{"overflow", `,"cached_tokens":9223372036854775808`, "invalid", false},
		{"over_input", `,"cached_tokens":101`, "inconsistent", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := ParseImageToolUsage(gjson.Parse(`{"input_tokens":100,"input_tokens_details":{"text_tokens":100,"image_tokens":0},"output_tokens":515,"output_tokens_details":{"image_tokens":515,"text_tokens":0}` + tc.cache + `}`))
			require.Equal(t, tc.state, u.Fields["cached_tokens"])
			require.Equal(t, tc.known, u.CacheKnown)
			require.Equal(t, tc.known, u.CacheSplitKnown)
			require.True(t, u.OutputSplitKnown, "input uncertainty must not erase output evidence")
			body, err := json.Marshal(u)
			require.NoError(t, err)
			var restored ImageToolUsage
			require.NoError(t, json.Unmarshal(body, &restored))
			require.Equal(t, u, &restored)
			require.True(t, restored.ValidEvidence())
		})
	}
}

func TestImageToolUsageRejectsForgedFrozenEvidence(t *testing.T) {
	for _, mutate := range []func(*ImageToolUsage){
		func(u *ImageToolUsage) { u.InputTokens = -1 },
		func(u *ImageToolUsage) { u.CacheKnown = true },
		func(u *ImageToolUsage) { u.Fields["cached_tokens"] = "derived" },
		func(u *ImageToolUsage) { u.Fields["unknown"] = "reported" },
		func(u *ImageToolUsage) { delete(u.Fields, "input_tokens") },
		func(u *ImageToolUsage) { u.ImageOutputTokens++ },
	} {
		u := ParseImageToolUsage(gjson.Parse(`{"input_tokens":100,"input_tokens_details":{"text_tokens":100,"image_tokens":0},"output_tokens":515,"output_tokens_details":{"image_tokens":515}}`))
		require.True(t, u.ValidEvidence())
		mutate(u)
		require.False(t, u.ValidEvidence())
	}
}

func TestImageToolUsageSplitEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, output, status string
		text                 int
	}{
		{"derive_text", `"output_tokens":515,"output_tokens_details":{"image_tokens":515}`, "derived", 0},
		{"derive_image", `"output_tokens":515,"output_tokens_details":{"text_tokens":15}`, "reported", 15},
		{"no_detail", `"output_tokens":515`, "missing", 0},
		{"invalid_is_not_missing", `"output_tokens":515,"output_tokens_details":{"image_tokens":515,"text_tokens":null}`, "invalid", 0},
		{"conflicting_sum", `"output_tokens":515,"output_tokens_details":{"image_tokens":515,"text_tokens":1}`, "inconsistent", 1},
		{"over_total", `"output_tokens":515,"output_tokens_details":{"image_tokens":516,"text_tokens":0}`, "inconsistent", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := ParseImageToolUsage(gjson.Parse(`{"input_tokens":10,"input_tokens_details":{"text_tokens":10,"image_tokens":0},"cached_tokens":0,` + tc.output + `}`))
			require.Equal(t, tc.status, u.Fields["output_tokens_details.text_tokens"])
			require.Equal(t, tc.text, u.TextOutputTokens)
			require.True(t, u.Known("input_tokens"))
		})
	}
	u := ParseImageToolUsage(gjson.Parse(`{"input_tokens":10,"input_tokens_details":{"text_tokens":10},"output_tokens":515,"output_tokens_details":{"image_tokens":515},"total_tokens":524}`))
	require.Equal(t, "inconsistent", u.Fields["total_tokens"])
	require.False(t, u.TotalsKnown)
	require.False(t, u.OutputSplitKnown)
}
