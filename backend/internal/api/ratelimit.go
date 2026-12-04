package api

import (
	"context"
	"fmt"
	"log"
	"time"
)

// 固定窗口限流参数。
//
// 用固定窗口而不是滑动窗口/令牌桶：计数只需一次 INCR + 一次 EXPIRE，
// 代价是窗口边界处允许 2 倍突发（59s 和 61s 各打满一次）。对"防刷"这个目标够用，
// 这个取舍要能一句话讲清楚，而不是假装它是精确限流。
const (
	rateLimitWindowSecs   = 60
	rateLimitMaxPerWindow = 60
)

// rateLimitOutcome 是一次频次校验的结果。
//
// 把"能不能查"（Available）和"查到了多少"（Count）分开：Redis 挂了不等于放行，
// 也不等于拒绝，而是"本次未经限流"——这个状态必须能被观测到，否则降级就是隐形的。
type rateLimitOutcome struct {
	Count     int64
	Limit     int
	Window    time.Duration
	Blocked   bool
	Available bool
	Message   string
}

// checkRateLimit 对 subject 做一次固定窗口频次校验。
//
// subject 用调用者身份（与审计的 username 同源），而不是客户端 IP：
// 同一个柜员换台机器仍然受同一份额度约束。
func (h *Handler) checkRateLimit(ctx context.Context, subject string) rateLimitOutcome {
	out := rateLimitOutcome{
		Limit:  rateLimitMaxPerWindow,
		Window: rateLimitWindowSecs * time.Second,
	}

	if h.cacheClient == nil {
		out.Message = "限流未启用（Redis 不可用），本阶段未做频次判定"
		return out
	}

	if subject == "" {
		subject = "anonymous"
	}

	count, err := h.cacheClient.IncrementRequestCount(ctx, subject, rateLimitWindowSecs)
	if err != nil {
		// 缓存故障不阻断主链路：限流是旁路控制，不能因为 Redis 抖动就把所有请求拒掉。
		// 但必须打 WARN 且让 stage 状态可见，否则"限流悄悄失效"没人知道。
		log.Printf("[WARN] rate limit check failed: subject=%s err=%v", subject, err)
		out.Message = "限流计数失败（Redis 异常），本次放行"
		return out
	}

	out.Available = true
	out.Count = count

	if count > rateLimitMaxPerWindow {
		out.Blocked = true
		out.Message = fmt.Sprintf("频次超限：%d 秒内第 %d 次调用（上限 %d）",
			rateLimitWindowSecs, count, rateLimitMaxPerWindow)
		return out
	}

	out.Message = fmt.Sprintf("频次校验通过（Redis 固定窗口 %d/%d）", count, rateLimitMaxPerWindow)
	return out
}
