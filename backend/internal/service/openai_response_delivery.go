package service

import (
	"io"

	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/gin-gonic/gin"
)

// writeOpenAIResponsesBody preserves Gin's write-error reporting while exposing
// delivery success to per-image accounting. Upstream token usage remains valid
// when the downstream write fails.
func writeOpenAIResponsesBody(c *gin.Context, statusCode int, contentType string, body []byte) bool {
	handled, err := writeOpenAICompactSSEBridge(c, statusCode, body)
	if !handled {
		if len(c.Writer.Header()["Content-Type"]) == 0 {
			c.Header("Content-Type", contentType)
		}
		c.Status(statusCode)
		var n int
		n, err = c.Writer.Write(body)
		if err == nil && n != len(body) {
			err = io.ErrShortWrite
		}
		if err == nil {
			err = pkghttputil.FlushResponse(c.Writer)
		}
	}
	if err != nil {
		_ = c.Error(err)
		c.Abort()
	}
	return err == nil
}
