package service

import (
	"time"

	"github.com/gin-gonic/gin"
)

const (
	openAIUsageCompletedAtKey             = "openai_usage_completed_at"
	openAIUpstreamRejectedWithoutUsageKey = "openai_upstream_rejected_without_usage"
)

// Parsers mark a complete upstream response before downstream delivery. The
// first terminal observation owns the timestamp, including a later [DONE].
func markOpenAIUsageCompleted(c *gin.Context, at time.Time) {
	if c == nil || at.IsZero() || !observedOpenAIUsageCompleted(c).IsZero() {
		return
	}
	c.Set(openAIUsageCompletedAtKey, at)
}

func observedOpenAIUsageCompleted(c *gin.Context) time.Time {
	if c == nil {
		return time.Time{}
	}
	value, _ := c.Get(openAIUsageCompletedAtKey)
	at, _ := value.(time.Time)
	return at
}

// markOpenAIUpstreamRejectedWithoutUsage marks an upstream HTTP >=400 error
// response that carried no token usage so captureOpenAIUsage records it as
// ignored rather than an unmetered consumption gap.
func markOpenAIUpstreamRejectedWithoutUsage(c *gin.Context) {
	if c == nil {
		return
	}
	c.Set(openAIUpstreamRejectedWithoutUsageKey, true)
}

func clearOpenAIUpstreamRejectedWithoutUsage(c *gin.Context) {
	if c == nil {
		return
	}
	c.Set(openAIUpstreamRejectedWithoutUsageKey, false)
}

func isOpenAIUpstreamRejectedWithoutUsage(c *gin.Context) bool {
	if c == nil {
		return false
	}
	value, _ := c.Get(openAIUpstreamRejectedWithoutUsageKey)
	rejected, _ := value.(bool)
	return rejected
}
