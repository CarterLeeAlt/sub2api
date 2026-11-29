package service

import (
	"time"

	"github.com/gin-gonic/gin"
)

const openAIUsageCompletedAtKey = "openai_usage_completed_at"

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
