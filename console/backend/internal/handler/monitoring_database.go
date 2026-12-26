package handler

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/slchris/qubes-air/console/internal/database"
)

type databaseQueryMetrics interface {
	QueryMetrics() database.QueryMetricsSnapshot
}

// WithQueryMetrics enables the read-only SQLite query metrics endpoint.
func (h *MonitoringHandler) WithQueryMetrics(metrics databaseQueryMetrics) *MonitoringHandler {
	h.queryMetrics = metrics
	return h
}

// GetDatabaseMetrics returns the top SQLite statement shapes ranked by
// cumulative time, mean time, and call count.
func (h *MonitoringHandler) GetDatabaseMetrics(c *gin.Context) {
	if h.queryMetrics == nil {
		c.JSON(http.StatusNotImplemented, ErrorResponse{
			Error:   http.StatusText(http.StatusNotImplemented),
			Message: "database query metrics are not configured",
			Code:    http.StatusNotImplemented,
		})
		return
	}
	c.JSON(http.StatusOK, h.queryMetrics.QueryMetrics())
}
