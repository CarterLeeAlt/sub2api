package service

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // Pacific promotion boundaries also work on minimal containers.
)

var officialContextBoundary = regexp.MustCompile(`Short context: ≤([0-9]+)K input tokens\. Long context: >([0-9]+)K input tokens\.`)
var officialPromotionBoundary = regexp.MustCompile(`Ultrafast costs [0-9]+ times the Standard rate through ([A-Za-z]+ [0-9]+, [0-9]{4}), and [0-9]+ times the Standard rate starting ([A-Za-z]+ [0-9]+, [0-9]{4}) \(Pacific time\)`)
var officialPriceModel = regexp.MustCompile(`^([a-z0-9][a-z0-9._-]*)(?: \((<[0-9]+K context length|short context|long context)\))?$`)

// Parse the official chat, image and specialized token tables. Audio, tools and
// fine-tuning have different billing units and are outside this catalog's scope.
// Reject unrecognized tables in supported sections instead of committing partial data.
func parseOpenAIOfficialPricing(body []byte) (map[string]PlatformModelPrice, []string, error) {
	text := strings.ReplaceAll(string(body), "\r\n", "\n")
	if !strings.HasPrefix(strings.TrimSpace(text), "# Pricing\n") || !strings.Contains(text, "Prices per 1M tokens.") {
		return nil, nil, errors.New("OpenAI pricing document title or USD token unit missing")
	}
	boundaries := officialContextBoundary.FindAllStringSubmatch(text, -1)
	threshold := 0
	if strings.Count(text, "Short context:") != len(boundaries) || strings.Count(text, "Long context:") != len(boundaries) {
		return nil, nil, errors.New("unrecognized official context definition")
	}
	for _, boundary := range boundaries {
		if boundary[1] != boundary[2] {
			return nil, nil, errors.New("inconsistent official context boundary")
		}
		value, err := strconv.Atoi(boundary[1])
		if err != nil || value <= 0 || value > 1000000 {
			return nil, nil, errors.New("invalid official context boundary")
		}
		if threshold != 0 && threshold != value*1000 {
			return nil, nil, errors.New("conflicting official context definitions")
		}
		threshold = value * 1000
	}
	var promotionEnd *time.Time
	if strings.Contains(text, "### Ultrafast promotion pricing data") {
		match := officialPromotionBoundary.FindStringSubmatch(text)
		if len(match) == 0 {
			return nil, nil, errors.New("official Ultrafast promotion dates are not recognized")
		}
		zone, err := time.LoadLocation("America/Los_Angeles")
		if err != nil {
			return nil, nil, err
		}
		last, err := time.ParseInLocation("January 2, 2006", match[1], zone)
		if err != nil {
			return nil, nil, err
		}
		start, err := time.ParseInLocation("January 2, 2006", match[2], zone)
		if err != nil || !last.AddDate(0, 0, 1).Equal(start) {
			return nil, nil, errors.New("official promotion dates are not contiguous")
		}
		promotionEnd = &start
	}
	models := make(map[string]PlatformModelPrice)
	notes := []string{}
	noteSeen := make(map[string]bool)
	seenRates := make(map[string]bool)
	section, tier, period := "", "", ""
	standardChat, standardImage := 0, 0
	lines := strings.Split(text, "\n")
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		switch line {
		case "Flagship models":
			section, tier = "chat", ""
		case "Images":
			section, tier = "image", ""
		case "Specialized models":
			section, tier = "specialized", ""
		case "Multimodal models", "Audio", "Tools", "Cloud platforms", "Fine-tuning":
			section, tier = "", ""
		case "Standard", "Batch", "Flex", "Fast", "Ultrafast":
			tier, period = strings.ToLower(line), ""
		}
		if section == "" {
			continue
		}
		if strings.HasPrefix(line, "### ") {
			if strings.Contains(line, "Ultrafast promotion") {
				tier, period = "ultrafast", "promotion"
			}
			if strings.Contains(line, "Ultrafast list") {
				tier, period = "ultrafast", "list"
			}
		}
		if strings.Contains(line, "|") {
			if tier == "" {
				return nil, nil, errors.New("official price table has no service tier")
			}
			headers := markdownPriceCells(line)
			if err := validateOfficialPriceHeaders(headers); err != nil {
				return nil, nil, err
			}
			if i+1 >= len(lines) || !officialPriceTableSeparator(lines[i+1], len(headers)) {
				return nil, nil, errors.New("missing official price table separator")
			}
			i += 2
			count := 0
			for ; i < len(lines) && strings.Contains(lines[i], "|"); i++ {
				cells := markdownPriceCells(lines[i])
				if len(cells) != len(headers) {
					return nil, nil, fmt.Errorf("official price row %d has %d cells, expected %d", i+1, len(cells), len(headers))
				}
				row := make(map[string]string)
				for at, header := range headers {
					row[header] = cells[at]
				}
				match := officialPriceModel.FindStringSubmatch(row["Model"])
				if match == nil {
					return nil, nil, fmt.Errorf("unrecognized official model ID %q", row["Model"])
				}
				name := match[1]
				modelThreshold := threshold
				if strings.HasPrefix(match[2], "<") {
					value, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(match[2], "<"), "K context length"))
					if err != nil || value <= 0 || value > 1000000 {
						return nil, nil, fmt.Errorf("invalid model context boundary %q", match[2])
					}
					if threshold == 0 || value*1000 != threshold {
						return nil, nil, fmt.Errorf("model context boundary %q disagrees with official short/long definition", match[2])
					}
					modelThreshold = value * 1000
				}
				contexts := []string{"all"}
				if _, ok := row["Short context input"]; ok {
					contexts = []string{"short", "long"}
				}
				if match[2] == "short context" || strings.HasPrefix(match[2], "<") {
					contexts = []string{"short"}
					if _, ok := row["Long context input"]; ok {
						contexts = append(contexts, "long")
					}
				}
				if match[2] == "long context" {
					contexts = []string{"long"}
				}
				kind := section
				if kind == "specialized" {
					kind = "chat"
				}
				model := models[name]
				if model.Model == "" {
					model = PlatformModelPrice{Model: name, Kind: kind, Source: "openai_official", SourceURL: OpenAIOfficialPricingURL, Rates: []PlatformPriceRate{}}
				}
				for _, contextBand := range contexts {
					rate := PlatformPriceRate{Tier: tier, Context: contextBand, Modality: "text"}
					if contextBand != "all" {
						if modelThreshold == 0 {
							return nil, nil, errors.New("official long context rates have no recognized threshold")
						}
						rate.ContextThresholdTokens = modelThreshold
					}
					if row["Modality"] != "" {
						rate.Modality = strings.ToLower(row["Modality"])
						if rate.Modality != "text" && rate.Modality != "image" {
							return nil, nil, fmt.Errorf("unsupported image pricing modality %q", rate.Modality)
						}
					}
					fields := []string{"Input", "Output", "Cached input", "30m write", "12h write"}
					if _, ok := row["Short context input"]; ok {
						prefix := "Short context "
						if contextBand == "long" {
							prefix = "Long context "
						}
						fields = []string{prefix + "input", prefix + "output", prefix + "cached input", prefix + "30m write", prefix + "12h write"}
					}
					values := make([]*float64, len(fields))
					for at, field := range fields {
						var err error
						values[at], err = parseOfficialDollarPrice(row[field])
						if err != nil {
							return nil, nil, fmt.Errorf("%s %s: %w", name, field, err)
						}
					}
					rate.Input, rate.Output, rate.CacheRead, rate.CacheWrite30m, rate.CacheWrite12h = values[0], values[1], values[2], values[3], values[4]
					if period != "" {
						if promotionEnd == nil {
							return nil, nil, errors.New("official list pricing has no promotion boundary")
						}
						rate.Timezone = "America/Los_Angeles"
						if period == "promotion" {
							rate.EffectiveUntil = promotionEnd
						} else {
							rate.EffectiveFrom = promotionEnd
						}
					}
					key := fmt.Sprintf("%s/%s/%s/%s/%s", name, tier, contextBand, rate.Modality, period)
					if seenRates[key] {
						return nil, nil, fmt.Errorf("duplicate official price row %s", key)
					}
					seenRates[key] = true
					model.Rates = append(model.Rates, rate)
				}
				models[name] = model
				count++
				if section == "chat" && tier == "standard" {
					standardChat++
				}
				if section == "image" && tier == "standard" {
					standardImage++
				}
			}
			if count == 0 {
				return nil, nil, errors.New("empty official price table")
			}
			i--
			continue
		}
		// Keep the official qualifications next to their prices, including endpoint,
		// regional, background and promotional rules not expressed by table cells.
		if len(line) > 60 && !strings.HasPrefix(line, "|") && !strings.HasPrefix(line, ">") && !strings.HasPrefix(line, "<") && !noteSeen[line] {
			notes = append(notes, line)
			noteSeen[line] = true
		}
	}
	if standardChat == 0 || standardImage == 0 {
		return nil, nil, errors.New("official pricing must contain standard chat and image tables")
	}
	cacheRule := "Cached input rates for GPT Image 2 and GPT-Image-2.5 only apply to images generated with the Responses API."
	if strings.Contains(text, cacheRule) {
		for name, model := range models {
			if name == "gpt-image-2" || strings.HasPrefix(name, "gpt-image-2.5-") {
				for i := range model.Rates {
					if model.Rates[i].CacheRead != nil {
						model.Rates[i].CacheReadEndpoints = []string{"/v1/responses"}
					}
				}
				models[name] = model
			}
		}
	} else if strings.Contains(text, "Cached input rates for GPT Image") {
		return nil, nil, errors.New("official image cache applicability rule changed")
	}
	return models, notes, nil
}

func markdownPriceCells(line string) []string {
	cells := strings.Split(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(line), "|"), "|"), "|")
	for i := range cells {
		cells[i] = strings.TrimSpace(cells[i])
	}
	return cells
}

func officialPriceTableSeparator(line string, columns int) bool {
	cells := markdownPriceCells(line)
	if len(cells) != columns {
		return false
	}
	for _, cell := range cells {
		cell = strings.TrimSuffix(strings.TrimPrefix(cell, ":"), ":")
		if len(cell) < 3 || strings.Trim(cell, "-") != "" {
			return false
		}
	}
	return true
}

func validateOfficialPriceHeaders(headers []string) error {
	supported := []string{
		"Model|Input|Output|Cached input",
		"Model|Modality|Input|Output|Cached input",
		"Model|Short context input|Short context output|Short context cached input|Short context 30m write|Short context 12h write|Long context input|Long context output|Long context cached input|Long context 30m write|Long context 12h write",
		"Category|Model|Input|Output|Cached input|30m write|12h write",
		"Category|Model|Input|Output|Cached input",
	}
	joined := strings.Join(headers, "|")
	for _, shape := range supported {
		if joined == shape {
			return nil
		}
	}
	return fmt.Errorf("unrecognized official pricing columns: %s", joined)
}

func parseOfficialDollarPrice(value string) (*float64, error) {
	if value == "" || value == "-" {
		return nil, nil
	}
	if value == "Free" {
		free := 0.0
		return &free, nil
	}
	if !strings.HasPrefix(value, "$") {
		return nil, fmt.Errorf("unrecognized USD price %q", value)
	}
	price, err := strconv.ParseFloat(strings.TrimPrefix(value, "$"), 64)
	if err != nil || math.IsInf(price, 0) || math.IsNaN(price) || price < 0 {
		return nil, fmt.Errorf("invalid USD price %q", value)
	}
	return &price, nil
}
