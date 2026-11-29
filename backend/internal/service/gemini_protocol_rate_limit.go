package service

import (
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

const (
	geminiRetryInfoTypeURL  = "type.googleapis.com/google.rpc.RetryInfo"
	geminiRetryInfoMaxDelay = 15 * time.Minute
)

var retryInRegex = regexp.MustCompile(`Please retry in ([0-9.]+)s`)

// ParseGeminiRateLimitResetTime parses the reset time advertised by the Gemini protocol.
func ParseGeminiRateLimitResetTime(body []byte) *int64 {
	errMsg := gjson.GetBytes(body, "error.message").String()
	if looksLikeGeminiDailyQuota(errMsg) {
		return nextGeminiDailyResetUnix()
	}
	return parseGeminiRetryDelayResetTime(body)
}

func parseGeminiRetryDelayResetTime(body []byte) *int64 {
	var found *int64
	gjson.GetBytes(body, "error.details").ForEach(func(_, detail gjson.Result) bool {
		if v := detail.Get("metadata.quotaResetDelay").String(); v != "" {
			if dur, err := time.ParseDuration(v); err == nil {
				ts := time.Now().Unix() + int64(math.Ceil(dur.Seconds()))
				found = &ts
				return false
			}
			return true
		}
		if detail.Get("@type").String() == geminiRetryInfoTypeURL {
			if dur, err := time.ParseDuration(detail.Get("retryDelay").String()); err == nil && dur > 0 {
				if dur > geminiRetryInfoMaxDelay {
					dur = geminiRetryInfoMaxDelay
				}
				ts := time.Now().Unix() + int64(math.Ceil(dur.Seconds()))
				found = &ts
				return false
			}
		}
		return true
	})
	if found != nil {
		return found
	}
	matches := retryInRegex.FindStringSubmatch(string(body))
	if len(matches) == 2 {
		if dur, err := time.ParseDuration(matches[1] + "s"); err == nil {
			ts := time.Now().Unix() + int64(math.Ceil(dur.Seconds()))
			return &ts
		}
	}
	return nil
}

func looksLikeGeminiDailyQuota(message string) bool {
	return strings.Contains(strings.ToLower(message), "per day")
}

func nextGeminiDailyResetUnix() *int64 {
	reset := geminiDailyResetTime(time.Now())
	ts := reset.Unix()
	return &ts
}

func geminiQuotaLocation() *time.Location {
	loc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		return time.FixedZone("PST", -8*3600)
	}
	return loc
}

func geminiDailyResetTime(now time.Time) time.Time {
	loc := geminiQuotaLocation()
	localNow := now.In(loc)
	start := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, loc)
	reset := start.Add(24 * time.Hour)
	if !reset.After(localNow) {
		reset = reset.Add(24 * time.Hour)
	}
	return reset
}
