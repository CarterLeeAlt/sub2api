package service

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

// The gzip fixture preserves every byte downloaded on 2026-11-30 from
// https://developers.openai.com/api/docs/pricing.md via http://127.0.0.1:20082.
// The digest covers the uncompressed response, including whitespace.
func readOfficialPricingDocumentFixture(t *testing.T) []byte {
	t.Helper()
	f, err := os.Open("testdata/openai_pricing.md.gz")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, f.Close()) })
	r, err := gzip.NewReader(f)
	require.NoError(t, err)
	body, err := io.ReadAll(r)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	require.Equal(t, "6ebbb366b72d25dbe6e77bd24ad09e5063f4872589b81b5a77b1b172d68da8d7", fmt.Sprintf("%x", sha256.Sum256(body)))
	require.Equal(t, "https://developers.openai.com/api/docs/pricing.md", OpenAIOfficialPricingURL)
	return body
}

// The 2026-12-13 gzip fixture preserves the live document after OpenAI merged
// Batch/Flex under #### subheadings and collapsed Ultrafast into a single table.
func readOfficialPricingDocument20261213Fixture(t *testing.T) []byte {
	t.Helper()
	f, err := os.Open("testdata/openai_pricing_20261213.md.gz")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, f.Close()) })
	r, err := gzip.NewReader(f)
	require.NoError(t, err)
	body, err := io.ReadAll(r)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	require.Equal(t, "2301e924118d49f37bc8260114bde9bef306e20ba1676746f84f9ac4d80bebde", fmt.Sprintf("%x", sha256.Sum256(body)))
	return body
}

func TestOfficialPricingDocument20261213Fixture(t *testing.T) {
	models, notes, err := parseOpenAIOfficialPricing(readOfficialPricingDocument20261213Fixture(t))
	require.NoError(t, err)
	require.Len(t, models, 51)
	require.NotEmpty(t, notes)
	rates := 0
	tiers := map[string]bool{}
	for _, model := range models {
		rates += len(model.Rates)
		for _, rate := range model.Rates {
			tiers[rate.Tier] = true
			if rate.Context != "all" {
				require.Equal(t, 272000, rate.ContextThresholdTokens, model.Model)
			}
		}
	}
	require.Equal(t, 223, rates)
	require.Equal(t, map[string]bool{"standard": true, "batch": true, "flex": true, "fast": true, "ultrafast": true}, tiers)

	// Batch-only new flagship model: Standard, Fast, Batch (short+long), no Flex/Ultrafast/Audio.
	astra63 := models["gpt-6.3-astra"]
	require.Len(t, astra63.Rates, 6)
	require.NotNil(t, astra63.rate("standard", "text", 1, time.Now()))
	require.NotNil(t, astra63.rate("fast", "text", 1, time.Now()))
	require.NotNil(t, astra63.rate("batch", "text", 1, time.Now()))
	require.Nil(t, astra63.rate("flex", "text", 1, time.Now()))
	require.Nil(t, astra63.rate("ultrafast", "text", 1, time.Now()))
	require.Nil(t, astra63.rate("standard", "audio", 1, time.Now()))

	// Batch and Flex subheadings both preserve separate rates for eligible models.
	astra6 := models["gpt-6-astra"]
	require.Len(t, astra6.Rates, 10)
	batchShort := astra6.rate("batch", "text", 1, time.Now())
	flexShort := astra6.rate("flex", "text", 1, time.Now())
	require.NotNil(t, batchShort)
	require.NotNil(t, flexShort)
	require.Equal(t, 5.0, *batchShort.Input)
	require.Equal(t, 5.0, *flexShort.Input)
	require.Equal(t, 12.5, *flexShort.CacheWrite12h)

	// Ultrafast single-table promotion boundary (2027-03-01 00:00 America/Los_Angeles = 08:00 UTC).
	boundary := time.Date(2027, time.March, 1, 8, 0, 0, 0, time.UTC)
	before := boundary.Add(-time.Second)
	after := boundary.Add(time.Second)
	for _, tc := range []struct {
		model                                 string
		promoShortIn, promoShortCache         float64
		promoLongIn, promoLongOut             float64
		regularShortIn, regularShortCache     float64
		regularLongIn, regularLongOut         float64
		regularLongCache, regularLongWrite12h float64
	}{
		{"gpt-6.2-astra", 24.0, 1.2, 48.0, 180.0, 48.0, 2.4, 96.0, 360.0, 4.8, 240.0},
		{"gpt-6.2-sol", 6.0, 0.3, 12.0, 45.0, 12.0, 0.6, 24.0, 90.0, 1.2, 60.0},
	} {
		m := models[tc.model]
		pShort := m.rate("ultrafast", "text", 1, before)
		pLong := m.rate("ultrafast", "text", 300000, before)
		rShortAt := m.rate("ultrafast", "text", 1, boundary)
		rShort := m.rate("ultrafast", "text", 1, after)
		rLong := m.rate("ultrafast", "text", 300000, after)
		require.NotNil(t, pShort, tc.model)
		require.NotNil(t, pLong, tc.model)
		require.NotNil(t, rShortAt, tc.model)
		require.NotNil(t, rShort, tc.model)
		require.NotNil(t, rLong, tc.model)
		require.Equal(t, boundary, pShort.EffectiveUntil.UTC())
		require.Equal(t, boundary, rShortAt.EffectiveFrom.UTC())
		require.Equal(t, "America/Los_Angeles", pShort.Timezone)
		require.Equal(t, "America/Los_Angeles", rShortAt.Timezone)
		require.Equal(t, tc.promoShortIn, *pShort.Input)
		require.Equal(t, tc.promoShortCache, *pShort.CacheRead)
		require.Equal(t, tc.promoLongIn, *pLong.Input)
		require.Equal(t, tc.promoLongOut, *pLong.Output)
		require.Equal(t, tc.regularShortIn, *rShort.Input)
		require.Equal(t, tc.regularShortCache, *rShort.CacheRead)
		require.Equal(t, tc.regularLongIn, *rLong.Input)
		require.Equal(t, tc.regularLongOut, *rLong.Output)
		require.Equal(t, tc.regularLongCache, *rLong.CacheRead)
		require.Equal(t, tc.regularLongWrite12h, *rLong.CacheWrite12h)
	}
	// Non-promotional Ultrafast models keep open-ended rates.
	for _, name := range []string{"gpt-6-astra", "gpt-6.1-sol"} {
		rate := models[name].rate("ultrafast", "text", 1, before)
		require.NotNil(t, rate)
		require.Nil(t, rate.EffectiveFrom)
		require.Nil(t, rate.EffectiveUntil)
	}

	// New specialized Healthcare and image models are included; excluded sections stay out.
	for _, included := range []string{"gpt-6.3-astra-healthcare", "gpt-6.1-terra-healthcare", "gpt-6-luna-healthcare", "gpt-image-2.6-sunburst", "gpt-image-2.6-flare"} {
		require.Contains(t, models, included)
	}
	for _, excluded := range []string{"gpt-live-1.1", "gpt-realtime-2.1", "tts-1", "gpt-transcribe", "gpt-4.1-2025-04-14"} {
		require.NotContains(t, models, excluded)
	}
}

func TestOfficialPricingSubheadingsAndInlinePromotions(t *testing.T) {
	live := string(readOfficialPricingDocument20261213Fixture(t))

	t.Run("rejects_unknown_subheading", func(t *testing.T) {
		changed := strings.Replace(live, "#### Flex", "#### Priority", 1)
		models, _, err := parseOpenAIOfficialPricing([]byte(changed))
		require.ErrorContains(t, err, "unrecognized official pricing subheading")
		require.Nil(t, models)
	})
	t.Run("rejects_unknown_h3_heading", func(t *testing.T) {
		changed := strings.Replace(live, "### Batch pricing data", "### Discounted pricing data", 1)
		models, _, err := parseOpenAIOfficialPricing([]byte(changed))
		require.ErrorContains(t, err, "unrecognized official pricing heading")
		require.Nil(t, models)
	})
	t.Run("rejects_unknown_h2_heading", func(t *testing.T) {
		changed := strings.Replace(live, "#### Flex", "## Flex", 1)
		models, _, err := parseOpenAIOfficialPricing([]byte(changed))
		require.ErrorContains(t, err, "unrecognized official pricing heading")
		require.Nil(t, models)
	})
	t.Run("rejects_duplicate_within_flex", func(t *testing.T) {
		row := "| gpt-5.2 | $0.875 | $7.00 | $0.0875 |"
		changed := strings.Replace(live, "#### Flex\n", "#### Flex\n", 1)
		idx := strings.Index(changed, "#### Flex")
		require.Greater(t, idx, 0)
		tail := strings.Replace(changed[idx:], row, row+"\n"+row, 1)
		models, _, err := parseOpenAIOfficialPricing([]byte(changed[:idx] + tail))
		require.ErrorContains(t, err, "duplicate official price row gpt-5.2/flex/all/text/")
		require.Nil(t, models)
	})
	t.Run("rejects_unrecognized_inline_promotion", func(t *testing.T) {
		changed := strings.Replace(live, "Starting March 1, Ultrafast costs 6× the Standard rate for these models.", "Pricing changes later.", 1)
		models, _, err := parseOpenAIOfficialPricing([]byte(changed))
		require.ErrorContains(t, err, "promotion rule is not recognized")
		require.Nil(t, models)
	})
	t.Run("rejects_rephrased_inline_promotion", func(t *testing.T) {
		changed := strings.Replace(live, "Promotional Ultrafast pricing for", "Ultrafast promotional pricing for", 1)
		models, _, err := parseOpenAIOfficialPricing([]byte(changed))
		require.ErrorContains(t, err, "promotion rule is not recognized")
		require.Nil(t, models)
	})
	t.Run("rejects_mixed_legacy_table_and_inline_promotion", func(t *testing.T) {
		mixed := officialPricingFixture + "\nPromotional Ultrafast pricing for GPT-6.2 Astra ends February 28, 2027 (Pacific time). Starting March 1, Ultrafast costs 6× the Standard rate for this model.\n"
		models, _, err := parseOpenAIOfficialPricing([]byte(mixed))
		require.ErrorContains(t, err, "conflicting official Ultrafast promotion formats")
		require.Nil(t, models)
	})
	t.Run("rejects_trailing_unrecognized_clause_in_same_inline_promotion_line", func(t *testing.T) {
		changed := strings.Replace(live, "for these models.", "for these models. Promotional Ultrafast pricing for GPT-6.1 Sol is available through April 2027.", 1)
		models, _, err := parseOpenAIOfficialPricing([]byte(changed))
		require.ErrorContains(t, err, "promotion rule is not recognized")
		require.Nil(t, models)
	})
	t.Run("parses_two_valid_inline_promotions_on_same_line", func(t *testing.T) {
		orig := "Promotional Ultrafast pricing for GPT-6.2 Astra and Sol ends February 28, 2027 (Pacific time). Starting March 1, Ultrafast costs 6× the Standard rate for these models."
		two := "Promotional Ultrafast pricing for GPT-6.2 Astra ends February 28, 2027 (Pacific time). Starting March 1, Ultrafast costs 6× the Standard rate for this model. Promotional Ultrafast pricing for GPT-6.2 Sol ends March 31, 2027 (Pacific time). Starting April 1, Ultrafast costs 6× the Standard rate for this model."
		changed := strings.Replace(live, orig, two, 1)
		models, _, err := parseOpenAIOfficialPricing([]byte(changed))
		require.NoError(t, err)
		mar1 := time.Date(2027, time.March, 1, 8, 0, 0, 0, time.UTC)
		apr1 := time.Date(2027, time.April, 1, 7, 0, 0, 0, time.UTC) // PDT (UTC-7)
		require.Equal(t, 48.0, *models["gpt-6.2-astra"].rate("ultrafast", "text", 1, mar1).Input)
		require.Equal(t, 6.0, *models["gpt-6.2-sol"].rate("ultrafast", "text", 1, mar1).Input)
		require.Equal(t, 12.0, *models["gpt-6.2-sol"].rate("ultrafast", "text", 1, apr1).Input)
	})
	t.Run("rejects_trailing_conflict_on_legacy_promotion_line", func(t *testing.T) {
		changed := strings.Replace(officialPricingFixture, "(Pacific time).", "(Pacific time). GPT-6.2 Sol promotion is extended through April 2027.", 1)
		models, _, err := parseOpenAIOfficialPricing([]byte(changed))
		require.ErrorContains(t, err, "unrecognized official Ultrafast promotion note")
		require.Nil(t, models)
	})
	t.Run("rejects_missing_standard_cell_for_inline_promotion", func(t *testing.T) {
		doc := `# Pricing
Flagship models
Prices per 1M tokens.
Standard
### Standard pricing data
| Model | Input | Output | Cached input |
| --- | --- | --- | --- |
| gpt-6.2-pro | $10.00 | $50.00 | - |
Ultrafast
### Ultrafast pricing data
| Model | Input | Output | Cached input |
| --- | --- | --- | --- |
| gpt-6.2-pro | $30.00 | $150.00 | $1.50 |
Promotional Ultrafast pricing for GPT-6.2 Pro ends December 31, 2027 (Pacific time). Starting January 1, 2028, Ultrafast costs 6× the Standard rate for this model.
Images
Standard
### Grouped Pricing Table data
| Model | Modality | Input | Output | Cached input |
| --- | --- | --- | --- | --- |
| gpt-image-2 | Image | $8.00 | $30.00 | $2.00 |
`
		models, _, err := parseOpenAIOfficialPricing([]byte(doc))
		require.ErrorContains(t, err, "missing Standard cached input rate")
		require.Nil(t, models)
	})
	t.Run("rejects_non_contiguous_inline_promotion_date", func(t *testing.T) {
		changed := strings.Replace(live, "Starting March 1,", "Starting March 2,", 1)
		models, _, err := parseOpenAIOfficialPricing([]byte(changed))
		require.ErrorContains(t, err, "not contiguous")
		require.Nil(t, models)
	})
	t.Run("rejects_unknown_inline_promotion_model", func(t *testing.T) {
		changed := strings.Replace(live, "GPT-6.2 Astra and Sol", "GPT-9.9 Ghost", 1)
		models, _, err := parseOpenAIOfficialPricing([]byte(changed))
		require.ErrorContains(t, err, "unknown model")
		require.Nil(t, models)
	})
	t.Run("preserves_nil_cells_and_explicit_year_single_model", func(t *testing.T) {
		doc := `# Pricing
Flagship models
Prices per 1M tokens.
Standard
### Standard pricing data
| Model | Input | Output | Cached input |
| --- | --- | --- | --- |
| gpt-6.2-pro | $10.00 | $50.00 | - |
Ultrafast
### Ultrafast pricing data
| Model | Input | Output | Cached input |
| --- | --- | --- | --- |
| gpt-6.2-pro | $30.00 | $150.00 | - |
Promotional Ultrafast pricing for GPT-6.2 Pro ends December 31, 2027 (Pacific time). Starting January 1, 2028, Ultrafast costs 6× the Standard rate for this model.
Images
Standard
### Grouped Pricing Table data
| Model | Modality | Input | Output | Cached input |
| --- | --- | --- | --- | --- |
| gpt-image-2 | Image | $8.00 | $30.00 | $2.00 |
`
		models, _, err := parseOpenAIOfficialPricing([]byte(doc))
		require.NoError(t, err)
		boundary := time.Date(2028, time.January, 1, 8, 0, 0, 0, time.UTC)
		before := models["gpt-6.2-pro"].rate("ultrafast", "text", 1, boundary.Add(-time.Second))
		after := models["gpt-6.2-pro"].rate("ultrafast", "text", 1, boundary)
		require.NotNil(t, before)
		require.NotNil(t, after)
		require.Equal(t, 30.0, *before.Input)
		require.Equal(t, 60.0, *after.Input)
		require.Equal(t, 300.0, *after.Output)
		require.Nil(t, after.CacheRead, "unavailable nil cells must stay nil after scaling")
		require.Nil(t, after.CacheWrite30m)
		require.Nil(t, after.CacheWrite12h)
	})
}

func TestOfficialPricingDocumentFixture(t *testing.T) {
	models, notes, err := parseOpenAIOfficialPricing(readOfficialPricingDocumentFixture(t))
	require.NoError(t, err)
	require.Len(t, models, 56)
	require.Len(t, notes, 9)
	rates := 0
	tiers := map[string]bool{}
	for _, model := range models {
		rates += len(model.Rates)
		for _, rate := range model.Rates {
			tiers[rate.Tier] = true
			if rate.Context != "all" {
				require.Equal(t, 272000, rate.ContextThresholdTokens, model.Model)
			}
		}
	}
	require.Equal(t, 236, rates)
	require.Equal(t, map[string]bool{"standard": true, "batch": true, "flex": true, "fast": true, "ultrafast": true}, tiers)
	// The current document uses <272K on these rows alongside the global rule.
	require.Len(t, models["gpt-5.5"].Rates, 8)
	require.Equal(t, "short", models["gpt-5.5"].Rates[0].Context)
	require.Equal(t, "long", models["gpt-5.5"].Rates[1].Context)
	require.Equal(t, 5.0, *models["gpt-5.5"].Rates[0].Input)
	require.Equal(t, 10.0, *models["gpt-5.5"].Rates[1].Input)
	for _, excluded := range []string{"gpt-live-1.1", "gpt-realtime-2.1", "tts-1", "gpt-transcribe", "gpt-4.1-2025-04-14"} {
		require.NotContains(t, models, excluded)
	}
}

func TestOfficialPricingTableLayout(t *testing.T) {
	body := string(readOfficialPricingDocumentFixture(t))
	wantModels, wantNotes, err := parseOpenAIOfficialPricing([]byte(body))
	require.NoError(t, err)
	for _, layout := range []string{"compact", "tabs", "aligned", "left_aligned", "right_aligned", "no_outer_pipes", "no_leading_pipe", "no_trailing_pipe", "crlf"} {
		t.Run(layout, func(t *testing.T) {
			lines := strings.Split(body, "\n")
			for i, line := range lines {
				if !strings.HasPrefix(line, "|") {
					continue
				}
				switch layout {
				case "compact":
					lines[i] = strings.ReplaceAll(line, " |", "|")
					lines[i] = strings.ReplaceAll(lines[i], "| ", "|")
				case "tabs":
					lines[i] = "  \t" + strings.ReplaceAll(line, "|", "\t|\t") + "  "
				case "aligned":
					lines[i] = strings.ReplaceAll(line, "---", ":-----:")
				case "left_aligned":
					lines[i] = strings.ReplaceAll(line, "---", ":---")
				case "right_aligned":
					lines[i] = strings.ReplaceAll(line, "---", "---:")
				case "no_outer_pipes":
					lines[i] = strings.Trim(line, "|")
				case "no_leading_pipe":
					lines[i] = strings.TrimPrefix(line, "|")
				case "no_trailing_pipe":
					lines[i] = strings.TrimSuffix(line, "|")
				}
			}
			changed := strings.Join(lines, "\n")
			if layout == "crlf" {
				changed = strings.ReplaceAll(changed, "\n", "\r\n")
			}
			models, notes, err := parseOpenAIOfficialPricing([]byte(changed))
			require.NoError(t, err)
			require.Equal(t, wantModels, models)
			require.Equal(t, wantNotes, notes)
		})
	}
}

func TestOfficialPricingRejectsTableChangesInEverySupportedSection(t *testing.T) {
	const header = "| Model | Input | Output | Cached input |\n"
	const separator = "| --- | --- | --- | --- |\n"
	const row = "| gpt-fixture | $1 | $2 | $0.1 |\n"
	for _, section := range []string{"Flagship models", "Images", "Specialized models"} {
		for name, table := range map[string]string{
			"model_name":          strings.Replace(header, "Model", "Model name", 1) + separator + row,
			"model_name_no_edges": "Model name|Input|Output|Cached input\n---|---|---|---\ngpt-fixture|$1|$2|$0.1\n",
			"category_name":       "| Category name | Model | Input | Output | Cached input |\n| --- | --- | --- | --- | --- |\n| Chat | gpt-fixture | $1 | $2 | $0.1 |\n",
			"category_model_name": "| Category | Model name | Input | Output | Cached input |\n| --- | --- | --- | --- | --- |\n| Chat | gpt-fixture | $1 | $2 | $0.1 |\n",
			"unknown_header":      "| Product | Price |\n| --- | --- |\n| gpt-fixture | $1 |\n",
			"unknown_column":      strings.Replace(header, "Cached input", "Cache price", 1) + separator + row,
			"extra_column":        strings.TrimSuffix(header, "\n") + " Extra |\n" + separator + row,
			"empty_column":        strings.TrimSuffix(header, "\n") + "|\n" + separator + row,
			"missing_separator":   header + row,
			"invalid_separator":   header + "| --- | invalid | --- | --- |\n" + row,
			"short_separator":     header + "| --- | --- | --- |\n" + row,
			"long_separator":      header + "| --- | --- | --- | --- | --- |\n" + row,
			"empty_separator":     header + "| --- | --- | --- ||\n" + row,
			"invalid_alignment":   header + "| --- | :---:: | --- | --- |\n" + row,
			"empty_table":         header + separator,
			"short_row":           header + separator + "| gpt-fixture | $1 | $2 |\n",
			"extra_empty_cell":    header + separator + strings.TrimSuffix(row, "\n") + "|\n",
		} {
			t.Run(section+"/"+name, func(t *testing.T) {
				body := officialPricingFixture + "\n" + section + "\nStandard\n" + table
				models, notes, err := parseOpenAIOfficialPricing([]byte(body))
				require.Error(t, err)
				require.Nil(t, models, "a rejected document must not publish partial rates")
				require.Nil(t, notes)
			})
		}
		t.Run(section+"/missing_tier", func(t *testing.T) {
			_, _, err := parseOpenAIOfficialPricing([]byte(officialPricingFixture + "\n" + section + "\n" + header + separator + row))
			require.ErrorContains(t, err, "no service tier")
		})
	}
}

func TestOfficialPricingUnsupportedSectionsRemainExcluded(t *testing.T) {
	wantModels, wantNotes, err := parseOpenAIOfficialPricing([]byte(officialPricingFixture))
	require.NoError(t, err)
	for _, section := range []string{"Multimodal models", "Audio", "Tools", "Cloud platforms", "Fine-tuning"} {
		t.Run(section, func(t *testing.T) {
			body := officialPricingFixture + "\n" + section + `
Standard
| Model name | Unrecognized unit |
| broken | separator |
| gpt-fixture | $1 / minute |
| Category | Model | Input | Output | Cached input |
| --- | --- | --- | --- | --- |
| Audio | gpt-fixture | $1 | $2 | $0.1 |
`
			models, notes, err := parseOpenAIOfficialPricing([]byte(body))
			require.NoError(t, err)
			require.Equal(t, wantModels, models)
			require.Equal(t, wantNotes, notes)
		})
	}
}

func TestOfficialPricingModelContextBoundary(t *testing.T) {
	const boundary = "Short context: ≤272K input tokens. Long context: >272K input tokens."
	for _, tc := range []struct {
		name, qualifier, global, band string
		threshold                     int
		wantErr                       bool
	}{
		{name: "all", global: boundary, band: "all"},
		{name: "matching_explicit", qualifier: " (<272K context length)", global: boundary, band: "short", threshold: 272000},
		{name: "numeric_not_text_comparison", qualifier: " (<000272K context length)", global: boundary, band: "short", threshold: 272000},
		{name: "short", qualifier: " (short context)", global: boundary, band: "short", threshold: 272000},
		{name: "long", qualifier: " (long context)", global: boundary, band: "long", threshold: 272000},
		{name: "different_global_matching_model", qualifier: " (<128K context length)", global: strings.ReplaceAll(boundary, "272", "128"), band: "short", threshold: 128000},
		{name: "independent_128K", qualifier: " (<128K context length)", global: boundary, wantErr: true},
		{name: "independent_300K", qualifier: " (<300K context length)", global: boundary, wantErr: true},
		{name: "zero", qualifier: " (<0K context length)", global: boundary, wantErr: true},
		{name: "overflow", qualifier: " (<999999999999999999999999K context length)", global: boundary, wantErr: true},
		{name: "changed_operator", qualifier: " (≤272K context length)", global: boundary, wantErr: true},
		{name: "missing_global", qualifier: " (<272K context length)", wantErr: true},
		{name: "missing_short_global", qualifier: " (short context)", wantErr: true},
		{name: "missing_long_global", qualifier: " (long context)", wantErr: true},
		{name: "disagreeing_bands", global: strings.Replace(boundary, ">272K", ">128K", 1), wantErr: true},
		{name: "two_disagreeing_definitions", global: boundary + "\n" + strings.ReplaceAll(boundary, "272", "128"), wantErr: true},
		{name: "two_identical_definitions", global: boundary + "\n" + boundary, band: "all"},
		{name: "extra_malformed_definition", global: boundary + "\nShort context: <128K input tokens. Long context: ≥128K input tokens.", wantErr: true},
		{name: "missing_long_definition", global: "Short context: ≤272K input tokens.", wantErr: true},
		{name: "zero_global", global: strings.ReplaceAll(boundary, "272", "0"), wantErr: true},
		{name: "oversized_global", global: strings.ReplaceAll(boundary, "272", "1000001"), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := strings.Replace(officialPricingFixture, boundary, tc.global, 1)
			body = strings.Replace(body, "| gpt-5-pro |", "| gpt-5-pro"+tc.qualifier+" |", 1)
			models, _, err := parseOpenAIOfficialPricing([]byte(body))
			if tc.wantErr {
				require.Error(t, err)
				require.Nil(t, models)
				return
			}
			require.NoError(t, err)
			rate := models["gpt-5-pro"].Rates[0]
			require.Equal(t, tc.band, rate.Context)
			require.Equal(t, tc.threshold, rate.ContextThresholdTokens)
		})
	}
	t.Run("no_bands_need_no_boundary", func(t *testing.T) {
		body := `# Pricing
Prices per 1M tokens.
Flagship models
Standard
|Model|Input|Output|Cached input|
|---|---|---|---|
|gpt-fixture|$1|$2|$0.1|
Images
Standard
|Model|Modality|Input|Output|Cached input|
|---|---|---|---|---|
|gpt-image-fixture|Image|$1|$2|$0.1|
`
		models, _, err := parseOpenAIOfficialPricing([]byte(body))
		require.NoError(t, err)
		for _, model := range models {
			require.Len(t, model.Rates, 1)
			require.Equal(t, "all", model.Rates[0].Context)
			require.Zero(t, model.Rates[0].ContextThresholdTokens)
		}
	})
	// Numeric annotations also appear on tables with separate short/long columns.
	for _, value := range []string{"128", "272"} {
		t.Run("split_columns_"+value, func(t *testing.T) {
			body := strings.Replace(officialPricingFixture, "| gpt-6-astra |", "| gpt-6-astra (<"+value+"K context length) |", 1)
			models, _, err := parseOpenAIOfficialPricing([]byte(body))
			if value != "272" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Len(t, models["gpt-6-astra"].Rates, 2)
			for _, rate := range models["gpt-6-astra"].Rates {
				require.Equal(t, 272000, rate.ContextThresholdTokens)
			}
		})
	}
}

func TestPlatformPricingRejectedDocumentPreservesSnapshot(t *testing.T) {
	body := string(readOfficialPricingDocumentFixture(t))
	for name, changed := range map[string]string{
		"model_header":           strings.Replace(body, "| Model |", "| Model name |", 1),
		"category_header":        strings.Replace(body, "| Category |", "| Category name |", 1),
		"column":                 strings.Replace(body, "Short context input |", "Input price |", 1),
		"separator":              strings.Replace(body, "| --- | --- |", "| --- | invalid |", 1),
		"invalid_model_boundary": strings.Replace(body, "<272K context length", "<0K context length", 1),
		"missing_boundary":       strings.Replace(body, "Short context: ≤272K input tokens. Long context: >272K input tokens.", "", 1),
		"conflicting_boundary":   body + "\nShort context: ≤128K input tokens. Long context: >128K input tokens.\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			s := NewPricingService(&config.Config{Pricing: config.PricingConfig{DataDir: dir}}, nil)
			c := s.openAIPrices
			c.fetcher = officialPriceFetcherFunc(func(context.Context, string) (OfficialPricingDocument, error) {
				return OfficialPricingDocument{Body: []byte(body), ETag: `"good"`}, nil
			})
			require.NoError(t, s.RefreshPlatformPricing(context.Background(), "openai"))
			previous, err := s.PlatformPricing("openai", "")
			require.NoError(t, err)
			snapshot := c.snapshot
			disk, err := os.ReadFile(c.path)
			require.NoError(t, err)
			c.fetcher = officialPriceFetcherFunc(func(_ context.Context, etag string) (OfficialPricingDocument, error) {
				require.Equal(t, `"good"`, etag)
				return OfficialPricingDocument{Body: []byte(changed), ETag: `"bad"`}, nil
			})
			err = s.RefreshPlatformPricing(context.Background(), "openai")
			require.Error(t, err)
			next, viewErr := s.PlatformPricing("openai", "")
			require.NoError(t, viewErr)
			require.Equal(t, "error", next.Status)
			require.Equal(t, err.Error(), next.LastError)
			require.Equal(t, previous.Models, next.Models)
			require.Equal(t, previous.Notes, next.Notes)
			require.Equal(t, previous.Version, next.Version)
			require.Equal(t, previous.UpdatedAt, next.UpdatedAt)
			require.Equal(t, snapshot, c.snapshot)
			after, err := os.ReadFile(c.path)
			require.NoError(t, err)
			require.Equal(t, disk, after, "failed refresh must preserve the exact successful disk snapshot")
			restarted := NewPricingService(&config.Config{Pricing: config.PricingConfig{DataDir: dir}}, nil)
			restarted.openAIPrices.restore()
			restored, err := restarted.PlatformPricing("openai", "")
			require.NoError(t, err)
			require.Equal(t, "ok", restored.Status)
			require.Empty(t, restored.LastError)
			require.Equal(t, previous.Models, restored.Models)
			require.Equal(t, previous.Notes, restored.Notes)
			require.Equal(t, snapshot, restarted.openAIPrices.snapshot)
			// A later successful refresh can advance the restored snapshot normally.
			restarted.openAIPrices.fetcher = officialPriceFetcherFunc(func(_ context.Context, etag string) (OfficialPricingDocument, error) {
				require.Equal(t, `"good"`, etag)
				return OfficialPricingDocument{Body: []byte(strings.Replace(body, "$10.00", "$11.00", 1)), ETag: `"next"`}, nil
			})
			require.NoError(t, restarted.RefreshPlatformPricing(context.Background(), "openai"))
			require.NotEqual(t, snapshot.Version, restarted.openAIPrices.snapshot.Version)
			require.Equal(t, `"next"`, restarted.openAIPrices.snapshot.ETag)
		})
	}
}
