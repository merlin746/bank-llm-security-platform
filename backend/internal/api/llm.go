package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// 推理与脱敏两个阶段的真实调用实现。
//
// 早先这两个阶段是硬编码的：不管有没有模型、有没有脱敏服务，
// 响应里都写着「LatencyMs: 46 / 推理完成」与「LatencyMs: 9 / 合规评分 98」。
// 那种写法的问题不是数据难看，而是**它不能失败**——线上模型挂了，前端仍然看到
// 一次绿色的「推理完成」。这里改成真实调用：成功就是实测耗时，失败就是 degraded
// 并把原因写进 stage，让"没做"和"做了"在响应里可区分。

const (
	// llmCallTimeout 是单次推理调用的上限。推理比检测慢得多，给到 30s。
	llmCallTimeout = 30 * time.Second

	// desensitizeTimeout 是输出脱敏调用的上限，脱敏本身是轻量计算。
	desensitizeTimeout = 8 * time.Second
)

// callAIWithTimeout 调用 FastAPI AI 服务并解析 JSON，支持自定义超时与取消。
//
// 与 callAI 的区别只有超时与 context：脱敏发生在请求链路里，必须能被上游取消，
// 否则客户端断开后这次调用还会占着连接直到超时。
func (h *Handler) callAIWithTimeout(
	ctx context.Context,
	path string,
	payload map[string]interface{},
	timeout time.Duration,
) (map[string]interface{}, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, h.aiBaseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("AI 服务返回 HTTP %d: %s", resp.StatusCode, truncate(string(data), 200))
	}

	var out map[string]interface{}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("AI 响应不是合法 JSON: %w", err)
	}
	return out, nil
}

// truncate 截断过长的错误响应，避免把整段 HTML 错误页写进 stage 与审计。
func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}

// chatMessage 是 OpenAI 兼容协议里的一条消息。
type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	Temperature float64       `json:"temperature,omitempty"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// runInference 执行管道第四阶段：调用受管控的推理后端。
//
// 返回 (stage, 模型输出)。未配置后端或调用失败时输出为空串，由第五阶段据此
// 判定「无输出可脱敏」，避免把空字符串当成一次成功的脱敏。
func (h *Handler) runInference(ctx context.Context, prompt string) (demoStage, string) {
	stage := demoStage{Key: "infer", Name: "LLM 推理节点", Owner: "-"}

	if h.llmBaseURL == "" {
		stage.Status = "degraded"
		stage.Message = "未配置推理后端（ai.llm_base_url 为空），推理节点未执行"
		stage.Extra = map[string]interface{}{"configured": false}
		return stage, ""
	}

	payload := chatRequest{
		Model: h.llmModel,
		Messages: []chatMessage{
			{Role: "user", Content: prompt},
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		stage.Status = "degraded"
		stage.Message = "推理请求序列化失败"
		stage.Extra = map[string]interface{}{"error": err.Error()}
		return stage, ""
	}

	endpoint := strings.TrimRight(h.llmBaseURL, "/") + "/v1/chat/completions"
	reqCtx, cancel := context.WithTimeout(ctx, llmCallTimeout)
	defer cancel()

	start := time.Now()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		stage.Status = "degraded"
		stage.Message = "构造推理请求失败：" + err.Error()
		return stage, ""
	}
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: llmCallTimeout}
	resp, err := client.Do(req)
	elapsed := int(time.Since(start).Milliseconds())
	if err != nil {
		stage.Status = "degraded"
		stage.LatencyMs = elapsed
		stage.Message = "推理后端不可用，推理节点未产生输出：" + err.Error()
		stage.Extra = map[string]interface{}{"configured": true, "error": err.Error()}
		return stage, ""
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		stage.Status = "degraded"
		stage.LatencyMs = elapsed
		stage.Message = "读取推理响应失败：" + err.Error()
		return stage, ""
	}

	var out chatResponse
	if err := json.Unmarshal(data, &out); err != nil {
		stage.Status = "degraded"
		stage.LatencyMs = elapsed
		stage.Message = fmt.Sprintf("推理响应不是合法 JSON（HTTP %d）", resp.StatusCode)
		return stage, ""
	}
	if out.Error != nil && out.Error.Message != "" {
		stage.Status = "degraded"
		stage.LatencyMs = elapsed
		stage.Message = "推理后端返回错误：" + out.Error.Message
		return stage, ""
	}
	if resp.StatusCode != http.StatusOK {
		stage.Status = "degraded"
		stage.LatencyMs = elapsed
		stage.Message = fmt.Sprintf("推理后端返回 HTTP %d", resp.StatusCode)
		return stage, ""
	}
	if len(out.Choices) == 0 {
		stage.Status = "degraded"
		stage.LatencyMs = elapsed
		stage.Message = "推理响应没有 choices，未得到模型输出"
		return stage, ""
	}

	content := out.Choices[0].Message.Content
	stage.Status = "pass"
	stage.LatencyMs = elapsed
	stage.Message = fmt.Sprintf("推理完成（model=%s，输出 %d 字符，实测耗时）", h.llmModel, len([]rune(content)))
	stage.Extra = map[string]interface{}{
		"configured":  true,
		"model":       h.llmModel,
		"outputChars": len([]rune(content)),
	}
	return stage, content
}

// runDesensitize 执行管道第五阶段：对模型输出做真实脱敏与合规评分。
//
// text 为空表示上游没有产生输出（未配置推理后端或推理失败）。此时阶段必须是
// degraded 而不是 pass——"没有内容可脱敏"和"脱敏通过"是两件完全不同的事。
func (h *Handler) runDesensitize(ctx context.Context, text string) demoStage {
	stage := demoStage{Key: "output-sanitize", Name: "输出脱敏与合规", Owner: "C"}

	if strings.TrimSpace(text) == "" {
		stage.Status = "degraded"
		stage.Message = "推理阶段未产生输出，脱敏节点未执行"
		return stage
	}

	start := time.Now()
	result, err := h.callAIWithTimeout(ctx, "/api/output/desensitize",
		map[string]interface{}{"text": text}, desensitizeTimeout)
	elapsed := int(time.Since(start).Milliseconds())
	stage.LatencyMs = elapsed

	if err != nil {
		stage.Status = "degraded"
		stage.Message = "脱敏服务不可用，本段输出未经脱敏：" + err.Error()
		stage.Extra = map[string]interface{}{"available": false, "error": err.Error()}
		return stage
	}

	entities := 0
	if list, ok := result["detected_entities"].([]interface{}); ok {
		entities = len(list)
	}
	score := 0.0
	if compliance, ok := result["compliance"].(map[string]interface{}); ok {
		if v, ok := compliance["score"].(float64); ok {
			score = v
		}
	}

	stage.Status = "pass"
	stage.Message = fmt.Sprintf("已脱敏 %d 个实体，合规评分 %.0f（实测耗时）", entities, score)
	stage.Extra = map[string]interface{}{
		"available":       true,
		"entityCount":     entities,
		"complianceScore": score,
		"desensitized":    result["desensitized_text"] != nil,
	}
	return stage
}
