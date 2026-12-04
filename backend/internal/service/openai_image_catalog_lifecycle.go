package service

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const officialModelDocsURL = "https://developers.openai.com/api/docs"

type imageModelLifecycle struct {
	ShutdownDates    map[string]string `json:"shutdown_dates"`
	DefaultSnapshots map[string]string `json:"default_snapshots"`
}

func (l *imageModelLifecycle) isRetired(id string, now time.Time) bool {
	if l == nil {
		return false
	}
	shutdownDate, ok := l.ShutdownDates[id]
	if !ok || shutdownDate == "" {
		return false
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return now.UTC().Format("2006-01-02") > shutdownDate
}

func fetchOfficialImageCatalog(ctx context.Context, client *http.Client, specURL, docsURL string, previous imageSpecSnapshot, now time.Time) (imageSpecSnapshot, error) {
	updated, err := fetchOfficialImageSpec(ctx, client, specURL, previous, now)
	if err != nil {
		return previous, err
	}
	lifecycle, err := fetchOfficialImageLifecycle(ctx, client, docsURL, updated.Models, now)
	if err != nil {
		return previous, err
	}
	if previous.Lifecycle == nil || !maps.Equal(previous.Lifecycle.ShutdownDates, lifecycle.ShutdownDates) ||
		!maps.Equal(previous.Lifecycle.DefaultSnapshots, lifecycle.DefaultSnapshots) {
		updated.Updated = now
	}
	updated.Lifecycle = lifecycle
	return updated, nil
}

func fetchOfficialImageLifecycle(ctx context.Context, client *http.Client, docsURL string, models map[string]imageEndpointSupport, now time.Time) (*imageModelLifecycle, error) {
	document, err := fetchOfficialModelMarkdown(ctx, client, docsURL+"/deprecations.md")
	if err != nil {
		return nil, err
	}
	shutdownDates, err := parseOfficialImageDeprecations(document, models)
	if err != nil {
		return nil, err
	}
	lifecycle := &imageModelLifecycle{
		ShutdownDates:    shutdownDates,
		DefaultSnapshots: make(map[string]string),
	}
	for id := range models {
		// A dated suffix only identifies which model page to read. The page's
		// Default snapshot field is the evidence that two IDs are equivalent.
		const datedSuffixLength = len("-2006-01-02")
		if len(id) <= datedSuffixLength || lifecycle.isRetired(id, now) {
			continue
		}
		alias, suffix := id[:len(id)-datedSuffixLength], id[len(id)-datedSuffixLength:]
		if _, found := models[alias]; !found || lifecycle.isRetired(alias, now) || !strings.HasPrefix(suffix, "-") {
			continue
		}
		if _, err := time.Parse("2006-01-02", suffix[1:]); err != nil {
			continue
		}
		if _, checked := lifecycle.DefaultSnapshots[alias]; checked {
			continue
		}
		page, err := fetchOfficialModelMarkdown(ctx, client, docsURL+"/models/"+url.PathEscape(alias)+".md")
		if err != nil {
			return nil, err
		}
		match := defaultImageSnapshotLine.FindStringSubmatch(page)
		if len(match) == 0 || !strings.Contains(page, "\nModel ID: `"+alias+"`") {
			return nil, fmt.Errorf("OpenAI model page for %q has no valid default snapshot", alias)
		}
		// Preserve a snapshot with endpoint support the alias cannot replace.
		lifecycle.DefaultSnapshots[alias] = alias
		if models[alias] == models[match[1]] {
			lifecycle.DefaultSnapshots[alias] = match[1]
		}
	}
	return lifecycle, nil
}

var defaultImageSnapshotLine = regexp.MustCompile("(?m)^- Default snapshot: `([^`\\s]+)`[ \\t\\r]*$")
var deprecationModelToken = regexp.MustCompile(`[A-Za-z0-9]+(?:[._-][A-Za-z0-9]+)*`)

type deprecationTableState struct {
	dateCol      int
	modelCol     int
	headerCols   int
	hasSeparator bool
	rows         int
}

func (s *deprecationTableState) resetTable() {
	s.dateCol, s.modelCol, s.headerCols, s.hasSeparator = -1, -1, 0, false
}

func parseOfficialImageDeprecations(doc string, models map[string]imageEndpointSupport) (map[string]string, error) {
	shutdownDates := make(map[string]string)
	tables := map[string]*deprecationTableState{
		"## Upcoming deprecations": {dateCol: -1, modelCol: -1},
		"## Past deprecations":     {dateCol: -1, modelCol: -1},
	}
	section := ""
	lineNo := 0
	for line := range strings.SplitSeq(doc, "\n") {
		lineNo++
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "## ") {
			section = line
			continue
		}
		if strings.HasPrefix(line, "#") {
			section = ""
			continue
		}
		table, tracked := tables[section]
		if !tracked {
			continue
		}
		if !strings.HasPrefix(line, "|") {
			table.resetTable()
			continue
		}
		cols := splitMarkdownTableRow(line)
		if table.headerCols > 0 && !table.hasSeparator {
			if len(cols) == table.headerCols && isMarkdownTableSeparator(cols) {
				table.hasSeparator = true
				continue
			}
			table.resetTable()
		}
		if isMarkdownTableSeparator(cols) {
			continue
		}
		if dateCol, modelCol, isHeader := parseDeprecationTableHeader(cols); isHeader {
			table.dateCol, table.modelCol, table.headerCols, table.hasSeparator = dateCol, modelCol, len(cols), false
			continue
		}
		if !table.hasSeparator || len(cols) <= table.modelCol {
			continue
		}
		modelCell := strings.TrimSpace(cols[table.modelCol])
		dateCell := ""
		if len(cols) > table.dateCol {
			dateCell = strings.TrimSpace(cols[table.dateCol])
		}
		var matchedIDs []string
		for _, id := range deprecationModelToken.FindAllString(modelCell, -1) {
			if isOfficialImageModelID(id, models) {
				matchedIDs = append(matchedIDs, id)
			}
		}
		if len(matchedIDs) > 0 {
			shutdownDate, err := parseOfficialShutdownDate(dateCell)
			if err != nil {
				return nil, fmt.Errorf("OpenAI deprecations %q line %d (%s): %w",
					strings.TrimPrefix(section, "## "), lineNo, strings.Join(matchedIDs, ", "), err)
			}
			for _, id := range matchedIDs {
				if existing, exists := shutdownDates[id]; exists && existing != shutdownDate {
					return nil, fmt.Errorf("OpenAI deprecations conflicting shutdown dates for %q: %s vs %s", id, existing, shutdownDate)
				}
				shutdownDates[id] = shutdownDate
			}
			table.rows++
			continue
		}
		if modelCell == "" || !hasOfficialShutdownDate(dateCell) {
			continue
		}
		table.rows++
	}
	for section, table := range tables {
		if table.rows <= 0 {
			return nil, fmt.Errorf("OpenAI deprecations page has no %q table rows", strings.TrimPrefix(section, "## "))
		}
	}
	return shutdownDates, nil
}

func splitMarkdownTableRow(line string) []string {
	trimmed := strings.TrimSpace(line)
	trimmed = strings.TrimPrefix(trimmed, "|")
	if strings.HasSuffix(trimmed, "|") && !hasTrailingOddBackslashes(trimmed[:len(trimmed)-1]) {
		trimmed = trimmed[:len(trimmed)-1]
	}
	var cols []string
	current := make([]byte, 0, len(trimmed))
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] == '|' && !hasTrailingOddBackslashes(trimmed[:i]) {
			cols = append(cols, string(current))
			current = current[:0]
			continue
		}
		if trimmed[i] == '\\' && i+1 < len(trimmed) && trimmed[i+1] == '|' && !hasTrailingOddBackslashes(trimmed[:i]) {
			current = append(current, '|')
			i++
			continue
		}
		current = append(current, trimmed[i])
	}
	cols = append(cols, string(current))
	return cols
}

func hasTrailingOddBackslashes(s string) bool {
	count := 0
	for i := len(s) - 1; i >= 0 && s[i] == '\\'; i-- {
		count++
	}
	return count%2 == 1
}

func parseDeprecationTableHeader(cols []string) (dateCol, modelCol int, ok bool) {
	dateCol, modelCol = -1, -1
	for i, col := range cols {
		normalized := strings.ToLower(strings.TrimSpace(col))
		switch {
		case normalized == "shutdown date":
			dateCol = i
		case strings.HasPrefix(normalized, "affected model"):
			modelCol = i
		}
	}
	return dateCol, modelCol, dateCol >= 0 && modelCol >= 0 && dateCol != modelCol
}

func isMarkdownTableSeparator(cols []string) bool {
	if len(cols) == 0 {
		return false
	}
	for _, col := range cols {
		trimmed := strings.TrimSpace(col)
		trimmed = strings.TrimPrefix(trimmed, ":")
		trimmed = strings.TrimSuffix(trimmed, ":")
		if len(trimmed) == 0 {
			return false
		}
		for _, r := range trimmed {
			if r != '-' {
				return false
			}
		}
	}
	return true
}

func hasOfficialShutdownDate(raw string) bool {
	cleaned := strings.TrimSpace(raw)
	if _, err := parseOfficialShutdownDate(cleaned); err == nil {
		return true
	}
	if rest, ok := strings.CutPrefix(cleaned, "**"); ok {
		if lead, _, found := strings.Cut(rest, "**"); found {
			_, err := parseOfficialShutdownDate(lead)
			return err == nil
		}
	}
	return false
}

func parseOfficialShutdownDate(raw string) (string, error) {
	cleaned := strings.TrimSpace(raw)
	for strings.HasPrefix(cleaned, "**") && strings.HasSuffix(cleaned, "**") && len(cleaned) >= 4 {
		cleaned = strings.TrimSpace(cleaned[2 : len(cleaned)-2])
	}
	for _, layout := range []string{"Jan 2, 2006", "January 2, 2006", "2006-01-02"} {
		if parsed, err := time.Parse(layout, cleaned); err == nil {
			return parsed.Format("2006-01-02"), nil
		}
	}
	return "", fmt.Errorf("invalid shutdown date %q", raw)
}

func isOfficialImageModelID(id string, models map[string]imageEndpointSupport) bool {
	_, listed := models[id]
	return listed || IsGPTImageGenerationModel(id) || id == "chatgpt-image-latest"
}

func fetchOfficialModelMarkdown(ctx context.Context, client *http.Client, endpoint string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("OpenAI model documentation %s: HTTP %d", req.URL.Path, resp.StatusCode)
	}
	const limit = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return "", err
	}
	if len(body) > limit {
		return "", fmt.Errorf("OpenAI model documentation %s is too large", req.URL.Path)
	}
	return string(body), nil
}

func (l *imageModelLifecycle) filterModelIDs(ids []string, now time.Time) []string {
	kept := make(map[string]bool, len(ids))
	for _, id := range ids {
		if !l.isRetired(id, now) {
			kept[id] = true
		}
	}
	for alias, snapshot := range l.DefaultSnapshots {
		if alias != snapshot && kept[alias] {
			delete(kept, snapshot)
		}
	}
	models := make([]string, 0, len(kept))
	for id := range kept {
		models = append(models, id)
	}
	return dedupeAndSortModelIDs(models)
}
