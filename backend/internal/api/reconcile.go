package api

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/chainwise/backend/internal/contract"
	"github.com/chainwise/backend/internal/mq"
)

// nodeHashPublishTimeout 是投递单条节点指纹的超时。
//
// 用独立超时而不是复用请求 ctx：请求 ctx 在 handler 返回时就被取消，
// 而投递是"返回之后才完成"的动作，沿用它等于让消息随机丢。
const nodeHashPublishTimeout = 3 * time.Second

// submitNodeHashes 把本次请求的四节点指纹投递到 MQ，由消费者汇集后对账。
//
// 主链路只做两件事：登记规范化载荷、投递消息。对账与异常回推全在消费端，
// 于是"同步返回"和"异步校验"互不阻塞——这是简历里"主链路只投 RabbitMQ 即返回"的落点。
//
// 演示环境由网关代四个节点投递（Submitter 按节点区分，想用同一提交者填两票会被拒），
// 生产环境应改成各节点各自投递，网关只保留自己那一票：这一行注释就是被追问时的口径。
func (h *Handler) submitNodeHashes(requestID, payload string) {
	if h.reconClient == nil || h.mqClient == nil || requestID == "" {
		return
	}

	h.reconClient.RegisterCanonical(requestID, payload)

	ctx, cancel := context.WithTimeout(context.Background(), nodeHashPublishTimeout)
	defer cancel()

	for _, nt := range contract.AllNodeTypes {
		msg := &mq.HashSubmitMessage{
			RequestID: requestID,
			NodeType:  int(nt),
			NodeHash:  contract.CalculateNodeHash(requestID, nt, payload),
			Submitter: fmt.Sprintf("node-%s", nt),
			Timestamp: time.Now().Unix(),
		}
		// 投递失败只告警、不回滚：审计已经落库，补投由重放脚本完成。
		// 不能因为 MQ 抖动就拒绝一个已经判完的请求——那是拿可用性换一致性。
		if err := h.mqClient.PublishHashSubmit(ctx, msg); err != nil {
			log.Printf("[WARN] publish node hash failed: request=%s node=%s err=%v", requestID, nt, err)
		}
	}
}
