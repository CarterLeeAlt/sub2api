package middleware

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/util/logredact"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

const requestPanickedKey = "http.request_panicked"

// Recovery records a request panic and returns the standard error response when
// the headers have not been sent. Install inside the access logger.
func Recovery() gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			recovered := recover()
			if recovered == nil {
				return
			}
			c.Abort()
			recoveredErr, _ := recovered.(error)
			if isBrokenPipe(recoveredErr) {
				_ = c.Error(recoveredErr)
				return
			}

			c.Set(requestPanickedKey, true)
			committed := c.Writer.Written()
			if !committed {
				response.ErrorWithDetails(c, http.StatusInternalServerError, infraerrors.UnknownMessage, infraerrors.UnknownReason, nil)
			}
			// Keep one stack, with the same frames in the output and the Ops index.
			logger.FromContext(c.Request.Context()).WithOptions(zap.AddStacktrace(zap.FatalLevel)).Error("http request panic recovered",
				zap.String("component", "http.recovery"),
				zap.String("method", c.Request.Method),
				zap.String("path", c.Request.URL.Path),
				zap.String("route", c.FullPath()),
				zap.Int("status_code", c.Writer.Status()),
				zap.Bool("response_committed", committed),
				zap.String("request_outcome", "failed"),
				zap.String("error", logredact.RedactText(fmt.Sprint(recovered))),
				zap.String("panic_stack", panicStack()),
			)
		}()
		c.Next()
	}
}

// Stack frames contain code locations without function arguments or request data.
func panicStack() string {
	var pcs [48]uintptr
	count := runtime.Callers(3, pcs[:])
	frames := runtime.CallersFrames(pcs[:count])
	var stack strings.Builder
	for {
		frame, more := frames.Next()
		_, _ = fmt.Fprintf(&stack, "%s\n\t%s:%d\n", frame.Function, frame.File, frame.Line)
		if !more {
			return stack.String()
		}
	}
}

func isBrokenPipe(err error) bool {
	if err == nil {
		return false
	}

	var opErr *net.OpError
	if !errors.As(err, &opErr) {
		return false
	}

	var syscallErr *os.SyscallError
	if !errors.As(opErr.Err, &syscallErr) {
		return false
	}

	msg := strings.ToLower(syscallErr.Error())
	return strings.Contains(msg, "broken pipe") || strings.Contains(msg, "connection reset by peer")
}
