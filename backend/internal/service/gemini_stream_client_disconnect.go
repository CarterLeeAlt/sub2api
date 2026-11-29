package service

import (
	"context"
	"errors"

	"github.com/gin-gonic/gin"
)

// Disconnect classification is independent of whether upstream usage was observed.
func geminiStreamClientDisconnected(c *gin.Context, err error) bool {
	return errors.Is(err, context.Canceled) ||
		(c != nil && c.Request != nil && c.Request.Context().Err() != nil)
}
