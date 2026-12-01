package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/chainwise/backend/internal/api"
	"github.com/chainwise/backend/internal/cache"
	"github.com/chainwise/backend/internal/config"
	"github.com/chainwise/backend/internal/contract"
	"github.com/chainwise/backend/internal/middleware"
	"github.com/chainwise/backend/internal/mq"
	"github.com/chainwise/backend/internal/store"
)

const (
	// shutdownGraceTimeout 是优雅关闭的等待上限。
	//
	// 必须不小于主链路最长在途请求的耗时：AI 代理超时为 15s（见 internal/api/ai.go），
	// 因此这里留 20s 余量。若该值小于在途请求耗时，关闭时必然掐断正在等 AI 的请求。
	shutdownGraceTimeout = 20 * time.Second

	// HTTP 基础超时。原实现未设置任何超时，慢连接可长期占住 goroutine 与连接数。
	readHeaderTimeout = 5 * time.Second
	readTimeout       = 15 * time.Second
	writeTimeout      = 30 * time.Second
	idleTimeout       = 60 * time.Second
)

func main() {
	if err := run(); err != nil {
		log.Printf("[ERROR] %v", err)
		// os.Exit 会跳过所有 defer，所以业务逻辑全部放在 run() 里，
		// 保证数据库 / Redis / MQ 的连接在退出前都能正常关闭。
		os.Exit(1)
	}
}

func run() error {
	cfgPath := "config.yaml"
	if len(os.Args) > 1 {
		cfgPath = os.Args[1]
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		return fmt.Errorf("load config failed: %w", err)
	}

	gin.SetMode(cfg.Server.Mode)

	// 演示账号口令：仓库不保存明文口令，未配置时生成一次性随机口令并打印到启动日志。
	if err := seedDemoAccounts(cfg.Demo.Password); err != nil {
		return fmt.Errorf("seed demo password failed: %w", err)
	}

	// 链下审计数据库：不可用时降级为"无审计模式"，主链路照常提供服务。
	var db *store.Store
	db, err = store.New(&cfg.Database)
	if err != nil {
		log.Printf("[WARN] database init failed: %v, audit log disabled", err)
		db = nil
	} else {
		defer func() {
			if cerr := db.Close(); cerr != nil {
				log.Printf("[WARN] close database failed: %v", cerr)
			}
		}()
		log.Println("[INFO] database connected (audit log enabled)")
	}

	// 初始化 Redis 缓存
	cacheClient, err := cache.New(&cfg.Redis)
	if err != nil {
		log.Printf("[WARN] redis init failed: %v, running without cache", err)
		cacheClient = nil
	} else {
		defer cacheClient.Close()
		log.Println("[INFO] redis connected")
	}

	// 初始化 RabbitMQ
	mqClient, err := mq.New(&cfg.RabbitMQ)
	if err != nil {
		log.Printf("[WARN] rabbitmq init failed: %v, running without MQ", err)
		mqClient = nil
	} else {
		defer mqClient.Close()
		log.Println("[INFO] rabbitmq connected")
	}

	// 初始化合约客户端
	accessCtrlClient := contract.NewAccessControlClient(&cfg.Fisco)
	complianceClient := contract.NewCompliancePolicyClient(&cfg.Fisco)
	reconClient := contract.NewNodeReconciliationClient(&cfg.Fisco)

	// 预加载策略到 Redis 缓存
	if cacheClient != nil && complianceClient != nil {
		ctx := context.Background()
		preloadFn := func() (interface{}, error) {
			return complianceClient.GetPolicyForCache()
		}
		if err := cacheClient.PreloadPolicies(ctx, preloadFn); err != nil {
			log.Printf("[WARN] policy preload failed: %v", err)
		} else {
			log.Println("[INFO] policies preloaded to cache")
		}
	}

	// 后台消费者用一个可取消的根 context 统一管理生命周期，
	// 关闭时先取消它，让消费者把手上的消息处理完再退出。
	backgroundCtx, stopBackground := context.WithCancel(context.Background())
	defer stopBackground()

	// 启动 MQ 消费服务（异步对账）
	if mqClient != nil {
		msgHandler := createHashSubmitHandler(reconClient, cacheClient)
		if err := mqClient.Consume(backgroundCtx, cfg.RabbitMQ.Queue, msgHandler); err != nil {
			log.Printf("[WARN] mq consumer start failed: %v", err)
		} else {
			log.Println("[INFO] mq consumer started")
		}
	}

	// 注册路由与中间件
	r := gin.New()
	r.Use(gin.Recovery())
	r.Use(middleware.RequestID(), middleware.AccessLog())

	handler := api.NewHandler(
		cacheClient, accessCtrlClient, complianceClient, reconClient, mqClient, db, cfg.AI.BaseURL,
	)
	handler.RegisterRoutes(r)

	srv := &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.Server.Port),
		Handler:           r,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
	}

	// NotifyContext 把信号与 context 打通：Ctrl+C 发 SIGINT，docker stop / k8s 发 SIGTERM。
	signalCtx, stopSignals := signal.NotifyContext(
		context.Background(), os.Interrupt, syscall.SIGTERM,
	)
	defer stopSignals()

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- srv.ListenAndServe()
	}()

	log.Printf("[INFO] chainwise backend starting on :%d", cfg.Server.Port)

	select {
	case err := <-serveErr:
		// 启动失败（端口占用等）：直接返回错误，defer 会关闭各连接。
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("http server error: %w", err)
		}
		return nil
	case <-signalCtx.Done():
		log.Println("[INFO] shutdown signal received, draining in-flight requests...")
	}

	// 第一步：停止接收新连接，等待在途请求完成。
	// 这里用 log.Printf 而不是 log.Fatalf —— Fatalf 内部调用 os.Exit，
	// 会跳过所有 defer，导致数据库与 MQ 连接被硬断。
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownGraceTimeout)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("[WARN] http server did not drain within %s: %v", shutdownGraceTimeout, err)
	} else {
		log.Println("[INFO] http server stopped")
	}

	// 第二步：HTTP 停完再停消费者，避免"正在写库 / 写链"的消息被中途打断。
	stopBackground()
	if mqClient != nil {
		if err := mqClient.WaitConsumer(shutdownGraceTimeout); err != nil {
			log.Printf("[WARN] mq consumer did not stop within %s: %v", shutdownGraceTimeout, err)
		} else {
			log.Println("[INFO] mq consumer stopped")
		}
	}

	log.Println("[INFO] shutdown complete")
	return nil
}

// seedDemoAccounts 为内置演示账号设置本次运行的口令。
//
// 口令来源优先级：demo.password（config.yaml，可被 CHAINWISE_DEMO_PASSWORD 覆盖）
// > 一次性随机口令。随机口令只打印到启动日志，因此仓库里既没有明文口令，也不存在
// "clone 下来就能直接登录"的固定哈希。
func seedDemoAccounts(configured string) error {
	if configured != "" {
		if err := api.SeedDemoPassword(configured); err != nil {
			return err
		}
		log.Println("[INFO] 演示账号口令来自配置（不在日志中输出）")
		return nil
	}

	password := randomPassword(12)
	if err := api.SeedDemoPassword(password); err != nil {
		return err
	}
	log.Printf("[WARN] demo.password 未配置，本次运行使用随机口令（每次启动都会变）：")
	log.Printf("[WARN]   admin / risk_01 / teller_01  口令 = %s", password)
	return nil
}

// randomPassword 生成指定长度的随机口令。
//
// 字符集刻意去掉 0/O/1/l/I 这类易混淆字符：这个口令是给人从日志里手抄或复制的。
func randomPassword(n int) string {
	const alphabet = "abcdefghijkmnpqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"

	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand 不可恢复；退回时间戳派生值，仍然不落仓库、不至于启动失败。
		return fmt.Sprintf("cw-%d", time.Now().UnixNano())
	}
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

// createHashSubmitHandler 创建 MQ 消息处理器：消费 Hash 提交消息并调用合约上链
func createHashSubmitHandler(reconClient *contract.NodeReconciliationClient, cacheClient *cache.Cache) mq.MessageHandler {
	return func(ctx context.Context, body []byte) error {
		var msg mq.HashSubmitMessage
		if err := json.Unmarshal(body, &msg); err != nil {
			// 消息体无法解析属于永久性错误，重试多少次都不会成功，
			// 因此返回一个不可重试的包装错误，由消费者直接转入死信队列。
			return mq.Permanent(fmt.Errorf("unmarshal hash submit message failed: %w", err))
		}

		log.Printf("[MQ] processing hash submit: request=%s nodeType=%d", msg.RequestID, msg.NodeType)

		// 调用合约提交节点 Hash
		ready, err := reconClient.SubmitNodeHash(msg.RequestID, msg.NodeType, msg.NodeHash)
		if err != nil {
			return fmt.Errorf("submit node hash to chain failed: %w", err)
		}

		// 如果四节点已全部提交，自动触发对账结果推送
		if ready {
			result, err := reconClient.GetReconciliationResult(msg.RequestID)
			if err == nil && cacheClient != nil {
				// 推送异常到 Redis 缓存（供大屏展示）
				if !result.Consistent {
					cacheClient.PushAnomaly(ctx, result)
				}
			}
			log.Printf("[MQ] reconciliation completed for request=%s consistent=%v", msg.RequestID, result.Consistent)
		}

		return nil
	}
}
