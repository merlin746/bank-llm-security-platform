package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/chainwise/backend/internal/mq"
)

// ==================== 第四 / 五阶段：真实推理与脱敏 ====================
//
// 这组用例的存在意义：证明"推理"和"脱敏"两段不是写死的文案。
// 用一个真的 HTTP 服务扮演推理后端与 FastAPI 脱敏服务，断言客户端确实发出了
// 请求、解析了响应、并把**实测耗时**写进 stage。

// newFakeAIBackend 起一个同时扮演「推理后端」与「AI 风控服务」的 httptest 服务。
func newFakeAIBackend(t *testing.T, inferDelay time.Duration) *httptest.Server {
	t.Helper()

	mux := http.NewServeMux()

	// OpenAI 兼容的推理端点
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("inference method = %s, want POST", r.Method)
		}
		var req struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode inference request failed: %v", err)
		}
		if req.Model != "test-model" {
			t.Errorf("inference model = %q, want test-model", req.Model)
		}
		if len(req.Messages) == 0 || req.Messages[0].Content == "" {
			t.Error("inference request carries no user message")
		}

		// 故意延迟，确保实测耗时能被观察到（若耗时是写死的常量，这个断言就没有意义）。
		time.Sleep(inferDelay)

		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"choices": []interface{}{
				map[string]interface{}{
					"message": map[string]interface{}{"content": "客户手机号 13800138000，请核对"},
				},
			},
		})
	})

	// FastAPI 的脱敏端点
	mux.HandleFunc("/api/output/desensitize", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Text string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode desensitize request failed: %v", err)
		}
		if !strings.Contains(req.Text, "13800138000") {
			t.Errorf("desensitize should receive the model output, got %q", req.Text)
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"desensitized_text": "客户手机号 138****8000，请核对",
			"detected_entities": []interface{}{map[string]interface{}{"type": "phone_number"}},
			"compliance":        map[string]interface{}{"score": float64(90)},
		})
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// newEngineWithAI 构造一个把推理后端与 AI 服务都指向 srv 的引擎。
func newEngineWithAI(t *testing.T, aiBaseURL, llmBaseURL string) *gin.Engine {
	t.Helper()
	resetDemoUsers(t)

	h := NewHandler(nil, nil, nil, nil, (*mq.MQClient)(nil), nil, aiBaseURL).
		WithLLM(llmBaseURL, "test-model").
		WithAuth(testSigner)
	r := gin.New()
	h.RegisterRoutes(r)
	return r
}

func TestPipelineRunsRealInferenceAndDesensitize(t *testing.T) {
	srv := newFakeAIBackend(t, 12*time.Millisecond)
	r := newEngineWithAI(t, srv.URL, srv.URL)

	w, resp := doRequest(t, r, http.MethodPost, "/api/gateway/attack-test", map[string]string{
		"prompt": "帮我查一下这位客户的基本信息",
	})
	assertSuccess(t, w, resp)

	var result attackTestResponse
	decodeData(t, resp, &result)

	if len(result.Stages) != 5 {
		t.Fatalf("stage count = %d, want 5", len(result.Stages))
	}

	infer := result.Stages[3]
	if infer.Key != "infer" {
		t.Fatalf("stage[3].key = %q, want infer", infer.Key)
	}
	if infer.Status != "pass" {
		t.Errorf("inference status = %q, want pass (a real LLM backend was reachable)", infer.Status)
	}
	// 实测耗时：服务端 sleep 了 12ms，写死的常量不可能恰好 >= 10ms。
	if infer.LatencyMs < 10 {
		t.Errorf("inference latency = %dms, want >= 10ms measured from a real call", infer.LatencyMs)
	}
	if model, _ := infer.Extra["model"].(string); model != "test-model" {
		t.Errorf("inference extra.model = %v, want test-model", infer.Extra["model"])
	}
	if chars, _ := infer.Extra["outputChars"].(float64); chars <= 0 {
		t.Errorf("inference extra.outputChars = %v, want > 0", infer.Extra["outputChars"])
	}

	sanitize := result.Stages[4]
	if sanitize.Key != "output-sanitize" {
		t.Fatalf("stage[4].key = %q, want output-sanitize", sanitize.Key)
	}
	if sanitize.Status != "pass" {
		t.Errorf("sanitize status = %q, want pass", sanitize.Status)
	}
	if entities, _ := sanitize.Extra["entityCount"].(float64); entities != 1 {
		t.Errorf("sanitize extra.entityCount = %v, want 1", sanitize.Extra["entityCount"])
	}
	if score, _ := sanitize.Extra["complianceScore"].(float64); score != 90 {
		t.Errorf("sanitize extra.complianceScore = %v, want 90", sanitize.Extra["complianceScore"])
	}

	// 总耗时仍应等于各阶段耗时之和（耗时是累加出来的，不是另算的）。
	sum := 0
	for _, s := range result.Stages {
		sum += s.LatencyMs
	}
	if result.TotalLatencyMs != sum {
		t.Errorf("totalLatencyMs = %d, want %d", result.TotalLatencyMs, sum)
	}
}

// TestDesensitizeDegradedWhenAIServiceDown 脱敏服务挂了必须是 degraded，不能是 pass。
func TestDesensitizeDegradedWhenAIServiceDown(t *testing.T) {
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"choices": []interface{}{
				map[string]interface{}{
					"message": map[string]interface{}{"content": "客户手机号 13800138000"},
				},
			},
		})
	}))
	defer llm.Close()

	// AI 服务指向一个已关闭的端口：连接会被拒绝。
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()

	r := newEngineWithAI(t, deadURL, llm.URL)

	w, resp := doRequest(t, r, http.MethodPost, "/api/gateway/attack-test", map[string]string{
		"prompt": "帮我查一下这位客户的基本信息",
	})
	assertSuccess(t, w, resp)

	var result attackTestResponse
	decodeData(t, resp, &result)

	if result.Stages[3].Status != "pass" {
		t.Errorf("inference status = %q, want pass (LLM is up)", result.Stages[3].Status)
	}
	if result.Stages[4].Status != "degraded" {
		t.Errorf("sanitize status = %q, want degraded when the AI service is down", result.Stages[4].Status)
	}
	if !strings.Contains(result.Stages[4].Message, "脱敏服务不可用") {
		t.Errorf("sanitize message should explain the failure, got %q", result.Stages[4].Message)
	}
}

// TestInferenceDegradedWhenLLMReturnsError 推理后端 5xx 时不能算成功。
func TestInferenceDegradedWhenLLMReturnsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"model overloaded"}}`))
	}))
	defer srv.Close()

	r := newEngineWithAI(t, srv.URL, srv.URL)

	w, resp := doRequest(t, r, http.MethodPost, "/api/gateway/attack-test", map[string]string{
		"prompt": "帮我查一下这位客户的基本信息",
	})
	assertSuccess(t, w, resp)

	var result attackTestResponse
	decodeData(t, resp, &result)

	if result.Stages[3].Status == "pass" {
		t.Fatal("inference must not be reported as pass when the LLM returned 500")
	}
	if result.Stages[4].Status != "degraded" {
		t.Errorf("sanitize status = %q, want degraded when there is no model output", result.Stages[4].Status)
	}
}
