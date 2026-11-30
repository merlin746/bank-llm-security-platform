package middleware

import (
	"log"
	"time"

	"github.com/gin-gonic/gin"
)

// healthPath 是健康检查路由，不对它记访问日志。
//
// 健康检查通常每几秒被探活一次，占比极高却不携带业务信息，
// 记进日志只会把真正有用的请求淹掉。
const healthPath = "/api/v1/health"

// AccessLog 输出结构化访问日志：方法、路径、状态码、耗时、来源 IP、请求标识。
//
// 请求标识是这条日志的价值所在——拿着它可以串起"一次调用的全部痕迹"
// （网关日志 → 审计表 → MQ 消息 → 链上交易）。
func AccessLog() gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()

		c.Next()

		if c.Request.URL.Path == healthPath {
			return
		}

		log.Printf("[HTTP] method=%s path=%s status=%d latency=%s ip=%s request_id=%s",
			c.Request.Method,
			c.Request.URL.Path,
			c.Writer.Status(),
			time.Since(start).Round(time.Microsecond),
			c.ClientIP(),
			RequestIDFromGin(c),
		)
	}
}
