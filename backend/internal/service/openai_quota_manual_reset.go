package service

import "time"

type openAIManualResetSelection struct {
	accountIdentity string
	memberIdentity  string
	creditID        string
	// persist is set before the first POST. Retries carry the saved creditID,
	// including an empty value when the upstream was asked to choose.
	persist func(creditID string) error
}

// earliestOpenAIResetCreditID selects a card only when the available list is complete.
// An empty result lets the upstream select the card for this manual redemption.
func earliestOpenAIResetCreditID(details *openAIRateLimitResetCreditDetails) string {
	if details == nil || !details.CreditListPresent || len(details.manualCredits) == 0 {
		return ""
	}
	if details.AvailableCount != nil && len(details.manualCredits) != *details.AvailableCount {
		return ""
	}
	var earliestID string
	var earliestAt time.Time
	seenIDs := make(map[string]struct{}, len(details.manualCredits))
	for _, credit := range details.manualCredits {
		expiresAt, err := parseOpenAIResetCreditTimestamp(credit.expiresAt)
		if credit.id == "" || err != nil {
			return ""
		}
		if _, duplicate := seenIDs[credit.id]; duplicate {
			return ""
		}
		seenIDs[credit.id] = struct{}{}
		if earliestID == "" || expiresAt.Before(earliestAt) {
			earliestID, earliestAt = credit.id, expiresAt
		}
	}
	return earliestID
}
