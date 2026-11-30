package mq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/chainwise/backend/internal/config"
)

type MessageHandler func(ctx context.Context, body []byte) error

const (
	// maxDeliveryAttempts 是一条消息最多被处理的次数（含首次投递）。
	//
	// 没有上限的 requeue 是危险的：一条"毒消息"（例如处理逻辑依赖的服务永久不可用）
	// 会被以微秒级速度反复重投，把 CPU 和一个消费者槽位全部占满。
	maxDeliveryAttempts = 3

	// retryCountHeader 记录该消息已经失败过几次，由消费者在重投时写入。
	retryCountHeader = "x-chainwise-retry"

	// dlqSuffix 死信队列后缀，最终仍然失败的消息落到这里等人工排查。
	dlqSuffix = ".dlq"

	// publishTimeout 是重投 / 转死信时的发布超时。
	//
	// 单独用新 context 而不是沿用消费者的根 context：关闭流程中根 context 已被取消，
	// 直接沿用它会导致"正在处理的消息既投不出去也确认不掉"。
	publishTimeout = 5 * time.Second
)

// permanentError 标记"重试也不会成功"的错误（例如消息体无法反序列化）。
type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }

func (e *permanentError) Unwrap() error { return e.err }

// Permanent 把错误标记为不可重试：消费者将直接把它转入死信队列，不再反复重投。
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return &permanentError{err: err}
}

// isPermanent 判断错误是否被标记为不可重试。
func isPermanent(err error) bool {
	var pe *permanentError
	return errors.As(err, &pe)
}

type MQClient struct {
	conn    *amqp.Connection
	channel *amqp.Channel
	cfg     *config.RabbitMQConfig

	// consumerWG 用于优雅关闭时等待消费者 goroutine 退出。
	consumerWG sync.WaitGroup
}

type HashSubmitMessage struct {
	RequestID string `json:"request_id"`
	NodeType  int    `json:"node_type"`
	NodeHash  string `json:"node_hash"`
	Submitter string `json:"submitter"`
	Timestamp int64  `json:"timestamp"`
}

type ReconSummaryMessage struct {
	RequestID     string `json:"request_id"`
	Consistent    bool   `json:"consistent"`
	ConsensusHash string `json:"consensus_hash"`
	AnomalyNodes  []int  `json:"anomaly_nodes"`
	ReconciledAt  int64  `json:"reconciled_at"`
}

func New(cfg *config.RabbitMQConfig) (*MQClient, error) {
	conn, err := amqp.Dial(cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("rabbitmq dial failed: %w", err)
	}

	ch, err := conn.Channel()
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("rabbitmq channel failed: %w", err)
	}

	if err := ch.ExchangeDeclare(
		cfg.Exchange, "direct", true, false, false, false, nil,
	); err != nil {
		ch.Close()
		conn.Close()
		return nil, fmt.Errorf("exchange declare failed: %w", err)
	}

	_, err = ch.QueueDeclare(
		cfg.Queue, true, false, false, false, nil,
	)
	if err != nil {
		ch.Close()
		conn.Close()
		return nil, fmt.Errorf("queue declare failed: %w", err)
	}

	if err := ch.QueueBind(
		cfg.Queue, cfg.RoutingKey, cfg.Exchange, false, nil,
	); err != nil {
		ch.Close()
		conn.Close()
		return nil, fmt.Errorf("queue bind failed: %w", err)
	}

	// 声明死信队列：重试耗尽的消息落到这里，而不是被静默丢弃。
	if _, err := ch.QueueDeclare(
		cfg.Queue+dlqSuffix, true, false, false, false, nil,
	); err != nil {
		ch.Close()
		conn.Close()
		return nil, fmt.Errorf("dead letter queue declare failed: %w", err)
	}

	if err := ch.QueueBind(
		cfg.Queue+dlqSuffix, cfg.Queue+dlqSuffix, cfg.Exchange, false, nil,
	); err != nil {
		ch.Close()
		conn.Close()
		return nil, fmt.Errorf("dead letter queue bind failed: %w", err)
	}

	return &MQClient{conn: conn, channel: ch, cfg: cfg}, nil
}

func (m *MQClient) Close() error {
	if err := m.channel.Close(); err != nil {
		return err
	}
	return m.conn.Close()
}

func (m *MQClient) PublishHashSubmit(ctx context.Context, msg *HashSubmitMessage) error {
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	return m.channel.PublishWithContext(ctx,
		m.cfg.Exchange, m.cfg.RoutingKey,
		false, false,
		amqp.Publishing{
			ContentType:  "application/json",
			DeliveryMode: amqp.Persistent,
			Timestamp:    time.Now(),
			Body:         body,
		},
	)
}

func (m *MQClient) PublishReconSummary(ctx context.Context, msg *ReconSummaryMessage) error {
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	return m.channel.PublishWithContext(ctx,
		m.cfg.Exchange, "recon.summary",
		false, false,
		amqp.Publishing{
			ContentType:  "application/json",
			DeliveryMode: amqp.Persistent,
			Timestamp:    time.Now(),
			Body:         body,
		},
	)
}

// Consume 启动消费者 goroutine。
//
// ctx 是可取消的：调用方取消 ctx（或关闭流程中主动取消）后，消费者会退出循环，
// 不再收取新消息——这正是优雅关闭所需要的语义。
func (m *MQClient) Consume(ctx context.Context, queue string, handler MessageHandler) error {
	msgs, err := m.channel.Consume(
		queue, "", false, false, false, false, nil,
	)
	if err != nil {
		return fmt.Errorf("consume failed: %w", err)
	}

	m.consumerWG.Add(1)
	go func() {
		defer m.consumerWG.Done()

		for {
			select {
			case <-ctx.Done():
				log.Println("[MQ] consumer stopped: context canceled")
				return
			case delivery, ok := <-msgs:
				if !ok {
					log.Println("[MQ] consumer channel closed")
					return
				}
				m.handleDelivery(ctx, delivery, handler)
			}
		}
	}()

	return nil
}

// WaitConsumer 等待消费者 goroutine 退出，最多等待 timeout。
func (m *MQClient) WaitConsumer(timeout time.Duration) error {
	done := make(chan struct{})
	go func() {
		m.consumerWG.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-time.After(timeout):
		return fmt.Errorf("consumer still running after %s", timeout)
	}
}

// handleDelivery 处理一条消息，并根据失败原因决定"重投"还是"转死信"。
//
// 投递语义是 at-least-once：可能重复投递，因此下游必须按消息里的业务主键做幂等
// （本项目的对账消息以 request_id 为唯一键，重复提交在合约层与审计层都被去重）。
func (m *MQClient) handleDelivery(ctx context.Context, d amqp.Delivery, handler MessageHandler) {
	err := handler(ctx, d.Body)
	if err == nil {
		if aerr := d.Ack(false); aerr != nil {
			log.Printf("[MQ] ack failed: %v", aerr)
		}
		return
	}

	attempts := retryCount(d) + 1
	if isPermanent(err) || attempts >= maxDeliveryAttempts {
		log.Printf("[MQ] giving up after %d attempt(s): err=%v", attempts, err)
		m.deadLetter(d, attempts, err)
		return
	}

	// 先重投成功、再确认原消息：如果重投失败就 requeue 原消息，保证消息不丢。
	if perr := m.republishWithRetry(d, attempts); perr != nil {
		log.Printf("[MQ] republish failed: %v, requeueing original message", perr)
		if nerr := d.Nack(false, true); nerr != nil {
			log.Printf("[MQ] nack failed: %v", nerr)
		}
		return
	}

	log.Printf("[MQ] retry scheduled (attempt %d/%d): err=%v", attempts, maxDeliveryAttempts, err)
	if aerr := d.Ack(false); aerr != nil {
		log.Printf("[MQ] ack failed: %v", aerr)
	}
}

// retryCount 从消息头读取已失败次数。
//
// AMQP 客户端反序列化整数时可能得到 int32 / int64 / int，这里全部兼容，
// 否则一次重启就能让重试计数归零，毒消息又会重新开始无限重投。
func retryCount(d amqp.Delivery) int {
	if d.Headers == nil {
		return 0
	}
	switch v := d.Headers[retryCountHeader].(type) {
	case int32:
		return int(v)
	case int64:
		return int(v)
	case int:
		return v
	case float64:
		return int(v)
	default:
		return 0
	}
}

// republishWithRetry 把消息带着自增的重试计数重新投递到业务队列。
func (m *MQClient) republishWithRetry(d amqp.Delivery, attempts int) error {
	headers := amqp.Table{}
	for k, v := range d.Headers {
		headers[k] = v
	}
	headers[retryCountHeader] = int32(attempts)

	ctx, cancel := context.WithTimeout(context.Background(), publishTimeout)
	defer cancel()

	contentType := d.ContentType
	if contentType == "" {
		contentType = "application/json"
	}

	return m.channel.PublishWithContext(ctx,
		m.cfg.Exchange, m.cfg.RoutingKey,
		false, false,
		amqp.Publishing{
			ContentType:  contentType,
			DeliveryMode: amqp.Persistent,
			Timestamp:    time.Now(),
			Headers:      headers,
			Body:         d.Body,
		},
	)
}

// deadLetter 把重试耗尽的消息投递到死信队列，并确认原消息。
//
// 相比直接丢弃，死信队列保留了消息体与最后一次的错误原因，排查时能直接看到
// "哪条消息、失败几次、为什么失败"。
func (m *MQClient) deadLetter(d amqp.Delivery, attempts int, cause error) {
	ctx, cancel := context.WithTimeout(context.Background(), publishTimeout)
	defer cancel()

	headers := amqp.Table{}
	for k, v := range d.Headers {
		headers[k] = v
	}
	headers[retryCountHeader] = int32(attempts)
	headers["x-chainwise-error"] = cause.Error()
	headers["x-chainwise-origin-queue"] = m.cfg.Queue

	contentType := d.ContentType
	if contentType == "" {
		contentType = "application/json"
	}

	err := m.channel.PublishWithContext(ctx,
		m.cfg.Exchange, m.cfg.Queue+dlqSuffix,
		false, false,
		amqp.Publishing{
			ContentType:  contentType,
			DeliveryMode: amqp.Persistent,
			Timestamp:    time.Now(),
			Headers:      headers,
			Body:         d.Body,
		},
	)
	if err != nil {
		log.Printf("[MQ] dead-letter publish failed: %v, dropping message", err)
		// 投不进死信队列时不 requeue：否则又回到无限重投的老问题。
		if nerr := d.Nack(false, false); nerr != nil {
			log.Printf("[MQ] nack failed: %v", nerr)
		}
		return
	}

	log.Printf("[MQ] message moved to dead letter queue: %s", m.cfg.Queue+dlqSuffix)
	if aerr := d.Ack(false); aerr != nil {
		log.Printf("[MQ] ack failed: %v", aerr)
	}
}
