package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/WeBankPartners/open-monitor/monitor-server/middleware"
	"github.com/WeBankPartners/open-monitor/monitor-server/middleware/log"
	"github.com/WeBankPartners/open-monitor/monitor-server/services/db"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

type logMetricCodeParams struct {
	Group  string `form:"group" json:"group" binding:"required"`
	Metric string `form:"metric" json:"metric"`
	Days   int    `form:"days" json:"days" binding:"required,oneof=3 7"`
	Token  string `json:"preview_token"`
}

func GetLogMetricCodeLabels(c *gin.Context) {
	if c.GetString("operatorName") == "" {
		middleware.ReturnTokenError(c)
		return
	}
	var param logMetricCodeParams
	if err := c.ShouldBindQuery(&param); err != nil {
		middleware.ReturnError(c, err, http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 60*time.Second)
	defer cancel()
	result, err := db.GetLogMetricCodePreview(ctx, param.Group, param.Metric, param.Days)
	if err != nil {
		middleware.ReturnError(c, err, http.StatusInternalServerError)
		return
	}
	middleware.ReturnSuccessData(c, result)
}

func DeleteExpiredLogMetricCodeLabels(c *gin.Context) {
	operator := c.GetString("operatorName")
	if operator == "" {
		middleware.ReturnTokenError(c)
		return
	}
	var param logMetricCodeParams
	if err := c.ShouldBindJSON(&param); err != nil {
		middleware.ReturnError(c, err, http.StatusBadRequest)
		return
	}
	if param.Metric == "" || len(param.Token) != 64 {
		middleware.ReturnError(c, fmt.Errorf("metric and preview token are required"), http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 60*time.Second)
	defer cancel()
	count, err := db.CleanupExpiredLogMetricCodes(ctx, param.Group, param.Metric, param.Days, param.Token)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, db.ErrLogMetricCodePreviewChanged) {
			status = http.StatusConflict
		}
		if errors.Is(err, db.ErrLogMetricCodeCleanupDisabled) {
			status = http.StatusForbidden
		}
		middleware.ReturnError(c, err, status)
		return
	}
	log.Info(nil, log.LOGGER_APP, "deleted expired business log code samples", zap.String("operator", operator),
		zap.String("logMetricGroup", param.Group), zap.String("metric", param.Metric), zap.Int("days", param.Days), zap.Int("codeCount", count))
	middleware.ReturnSuccessData(c, gin.H{"deleted_codes": count})
}
