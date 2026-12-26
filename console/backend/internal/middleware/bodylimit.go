package middleware

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// defaultMaxBodyBytes matches config.DefaultMaxBodyBytes; duplicated here so the
// middleware package does not import config (config already imports middleware).
const defaultMaxBodyBytes int64 = 1 << 20

// bodyLimitContextKey stores the active limit so handlers can refuse a declared
// Content-Length over the cap before reading and drain the rest of an undeclared
// body after binding the first JSON value.
const bodyLimitContextKey = "middleware.bodylimit.bytes"

// BodyLimit caps the number of bytes read from a request body.
//
// It wraps the body in http.MaxBytesReader, so reads past the limit fail with
// *http.MaxBytesError. Handlers that bind the body surface that error, and
// handler.respondError maps it to 413. Applied per request, this stops a single
// client from growing console memory without bound.
func BodyLimit(maxBytes int64) gin.HandlerFunc {
	if maxBytes <= 0 {
		maxBytes = defaultMaxBodyBytes
	}
	return func(c *gin.Context) {
		c.Set(bodyLimitContextKey, maxBytes)
		if c.Request.Body != nil {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes)
		}
		c.Next()
	}
}

// BodyLimitBytes returns the cap BodyLimit applied to this request, or the
// default when BodyLimit did not run.
func BodyLimitBytes(c *gin.Context) int64 {
	if value, ok := c.Get(bodyLimitContextKey); ok {
		if limit, ok := value.(int64); ok && limit > 0 {
			return limit
		}
	}
	return defaultMaxBodyBytes
}
