package httputil

import (
	"io"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type failingResponseFlush struct {
	*httptest.ResponseRecorder
	calls int
}

func (w *failingResponseFlush) FlushError() error { w.calls++; return io.ErrClosedPipe }

func TestFlushResponseRetainsUnderlyingGinWriteFailure(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, ginWrapped := range []bool{false, true} {
		t.Run(map[bool]string{false: "net/http", true: "Gin"}[ginWrapped], func(t *testing.T) {
			writer := &failingResponseFlush{ResponseRecorder: httptest.NewRecorder()}
			if ginWrapped {
				c, _ := gin.CreateTestContext(writer)
				require.ErrorIs(t, FlushResponse(c.Writer), io.ErrClosedPipe)
				require.True(t, c.Writer.Written(), "Gin header bookkeeping must stay committed")
			} else {
				require.ErrorIs(t, FlushResponse(writer), io.ErrClosedPipe)
			}
			require.Equal(t, 1, writer.calls)
		})
	}
	writer := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(writer)
	require.NoError(t, FlushResponse(c.Writer))
	require.True(t, writer.Flushed)
}
