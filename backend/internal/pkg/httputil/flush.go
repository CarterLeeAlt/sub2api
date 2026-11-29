package httputil

import "net/http"

// FlushResponse preserves error-aware middleware and bypasses Gin's error-less
// Flush after committing its header bookkeeping. Plain net/http writers use the
// standard controller, including its optional Unwrap chain.
func FlushResponse(w http.ResponseWriter) error {
	if flusher, ok := w.(interface{ FlushError() error }); ok {
		return flusher.FlushError()
	}
	if writer, ok := w.(interface {
		WriteHeaderNow()
		Unwrap() http.ResponseWriter
	}); ok {
		writer.WriteHeaderNow()
		return FlushResponse(writer.Unwrap())
	}
	return http.NewResponseController(w).Flush()
}
