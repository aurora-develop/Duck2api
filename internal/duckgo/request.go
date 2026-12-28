package duckgo

import (
	"aurora/httpclient"
	duckgotypes "aurora/typings/duckgo"
	officialtypes "aurora/typings/official"
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

var (
	Token     = &XqdgToken{}
	FEVersion = &XqdgToken{}
	UA        = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/159.0.0.0 Safari/537.36"
)

type XqdgToken struct {
	Token      string                     `json:"token"`
	Challenges map[string]storedChallenge `json:"-"` // 按出口代理保存的下一轮挑战
	M          sync.Mutex                 `json:"-"`
	ExpireAt   time.Time                  `json:"expire"`
}

type storedChallenge struct {
	raw string
	at  time.Time
}

const vqdChallengeTTL = 2 * time.Minute

// InitXVQD 为一次上游请求领取一个独占的 X-Vqd-Hash-1。
//
// duck.ai 前端会把每个响应头 x-vqd-hash-1 里的挑战算成下一次请求要用的 token,
// 同一个 token 不会被并发复用。这里遵循同样的生命周期:
//  1. 优先取上一个响应留下的 Challenge, 计算成 token 后交给当前调用方;
//  2. 没有可用 Challenge 时请求 /status 领取新挑战。
//
// 挑战按 proxyUrl 分桶保存: 代理池会为不同请求轮换出口 IP, 而挑战与出口 IP 绑定,
// 跨代理复用会被上游以 418 拒绝。
//
// 无论走哪条路径, 返回的 token 都只属于本次调用, 不会与其他并发请求共享。
func InitXVQD(client httpclient.AuroraHttpClient, proxyUrl string) (string, error) {
	Token.M.Lock()
	var challenge string
	if Token.Challenges != nil {
		if stored, ok := Token.Challenges[proxyUrl]; ok {
			delete(Token.Challenges, proxyUrl)
			if time.Since(stored.at) <= vqdChallengeTTL {
				challenge = stored.raw
			}
		}
	}
	Token.M.Unlock()

	if challenge != "" {
		if token, err := GenerateVQDHash(challenge); err == nil {
			return token, nil
		}
	}

	status, err := postStatus(client, proxyUrl)
	if err != nil {
		return "", err
	}
	defer status.Body.Close()
	vqdHash := status.Header.Get("x-vqd-hash-1")
	if vqdHash == "" {
		return "", errors.New("no x-vqd-hash-1 token")
	}
	return GenerateVQDHash(vqdHash)
}

// StoreVQDChallenge 保存上游响应头里下发的下一轮 x-vqd-hash-1 挑战,
// 供同一出口代理上的下一次 InitXVQD 使用。已有待用挑战时保留先到的那个。
func StoreVQDChallenge(proxyUrl string, challenge string) {
	if challenge == "" {
		return
	}
	Token.M.Lock()
	defer Token.M.Unlock()
	if Token.Challenges == nil {
		Token.Challenges = make(map[string]storedChallenge)
	}
	if len(Token.Challenges) >= 64 {
		Token.Challenges = make(map[string]storedChallenge)
	}
	if _, exists := Token.Challenges[proxyUrl]; !exists {
		Token.Challenges[proxyUrl] = storedChallenge{raw: challenge, at: time.Now()}
	}
}

func postStatus(client httpclient.AuroraHttpClient, proxyUrl string) (*http.Response, error) {
	if proxyUrl != "" {
		client.SetProxy(proxyUrl)
	}
	header := createHeader()
	header.Set("accept", "*/*")
	header.Set("cache-control", "no-store")
	header.Set("priority", "u=1, i")
	delete(header, "origin")
	header.Set("x-vqd-accept", "1")
	header.Set("x-ddg-journey-id", RandomHex(16))
	response, err := client.Request(httpclient.GET, "https://duck.ai/duckchat/v1/status", header, nil, nil)
	if err != nil {
		return nil, err
	}
	return response, nil
}

func POSTconversation(client httpclient.AuroraHttpClient, request duckgotypes.ApiRequest, token string, proxyUrl string) (*http.Response, error) {
	if proxyUrl != "" {
		client.SetProxy(proxyUrl)
	}

	maxRetries := 3
	var response *http.Response
	var err error

	for i := 0; i <= maxRetries; i++ {
		response, err = postConversationOnce(client, request, token)
		if err != nil {
			return nil, err
		}

		StoreVQDChallenge(proxyUrl, response.Header.Get("x-vqd-hash-1"))

		if response.StatusCode != http.StatusTeapot && response.StatusCode != http.StatusTooManyRequests {
			return response, nil
		}

		response.Body.Close()
		ResetXVQD()
		// 首次重试优先使用 418/429 响应头里的新挑战; 连续失败时强制回 /status 换新,
		// 避免服务端把刚被拒绝的挑战原样回传导致空转。
		if i == 0 {
			StoreVQDChallenge(proxyUrl, response.Header.Get("x-vqd-hash-1"))
		}
		time.Sleep(time.Duration(i+1) * 120 * time.Millisecond)
		token, err = InitXVQD(client, proxyUrl)
		if err != nil {
			return nil, err
		}
	}

	return response, nil
}

func Handle_request_error(c *gin.Context, response *http.Response) bool {
	if response.StatusCode != 200 {
		// Try read response body as JSON
		var error_response map[string]interface{}
		err := json.NewDecoder(response.Body).Decode(&error_response)
		if err != nil {
			// Read response body
			body, _ := io.ReadAll(response.Body)
			c.JSON(response.StatusCode, gin.H{"error": gin.H{
				"message": "Unknown error",
				"type":    "internal_server_error",
				"param":   nil,
				"code":    "500",
				"details": string(body),
			}})
			return true
		}
		c.JSON(response.StatusCode, gin.H{"error": gin.H{
			"message": error_response["detail"],
			"type":    response.Status,
			"param":   nil,
			"code":    "error",
		}})
		return true
	}
	return false
}

const AcceptLanguage = "zh-CN,zh;q=0.9,en-US;q=0.8,en;q=0.7"

func createHeader() httpclient.AuroraHeaders {
	header := make(httpclient.AuroraHeaders)
	header.Set("accept-language", AcceptLanguage)
	header.Set("origin", "https://duck.ai")
	header.Set("referer", "https://duck.ai/")
	header.Set("sec-ch-ua", `"Google Chrome";v="159", "Not/A)Brand";v="8", "Chromium";v="159"`)
	header.Set("sec-ch-ua-mobile", "?0")
	header.Set("sec-ch-ua-platform", `"Windows"`)
	header.Set("sec-fetch-dest", "empty")
	header.Set("sec-fetch-mode", "cors")
	header.Set("sec-fetch-site", "same-origin")
	header.Set("user-agent", UA)
	return header
}

func postConversationOnce(client httpclient.AuroraHttpClient, request duckgotypes.ApiRequest, token string) (*http.Response, error) {
	bodyJSON, err := json.Marshal(request)
	if err != nil {
		return &http.Response{}, err
	}
	header := createHeader()
	header.Set("accept", "text/event-stream")
	header.Set("content-type", "application/json")
	header.Set("priority", "u=1, i")
	header.Set("x-ddg-journey-id", RandomHex(16))
	header.Set("x-fe-signals", CreateFESignals())
	header.Set("x-duckai-consent-purposes", "user-location,image-generation,web-search,url-fetch")
	header.Set("x-duckai-continuation", "resubmit-context")
	header.Set("x-duckai-response-id", uuid.NewString())
	header.Set("x-duckai-tool-approval", "web-search")
	if feVersion, err := InitFEVersion(client, ""); err == nil && feVersion != "" {
		header.Set("x-fe-version", feVersion)
	}
	header.Set("x-vqd-hash-1", token)
	return client.Request(httpclient.POST, "https://duck.ai/duckchat/v1/chat", header, nil, bytes.NewBuffer(bodyJSON))
}

func InitFEVersion(client httpclient.AuroraHttpClient, proxyUrl string) (string, error) {
	if FEVersion == nil {
		FEVersion = &XqdgToken{
			Token: "",
			M:     sync.Mutex{},
		}
	}
	FEVersion.M.Lock()
	defer FEVersion.M.Unlock()
	if FEVersion.Token != "" && FEVersion.ExpireAt.After(time.Now()) {
		return FEVersion.Token, nil
	}

	if proxyUrl != "" {
		client.SetProxy(proxyUrl)
	}
	header := createHeader()
	header.Set("accept", "text/html")
	response, err := client.Request(httpclient.GET, "https://duck.ai/", header, nil, nil)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()

	body, err := io.ReadAll(response.Body)
	if err != nil {
		return "", err
	}
	versionTagMatch := regexp.MustCompile(`data-version-tag="([^"]+)"`).FindSubmatch(body)
	versionShaMatch := regexp.MustCompile(`data-version-sha="([^"]+)"`).FindSubmatch(body)
	if len(versionTagMatch) < 2 || len(versionShaMatch) < 2 {
		return "", errors.New("duck.ai version metadata not found")
	}

	FEVersion.Token = fmt.Sprintf("%s-%s", versionTagMatch[1], versionShaMatch[1])
	FEVersion.ExpireAt = time.Now().Add(30 * time.Minute)
	return FEVersion.Token, nil
}

func CreateFESignals() string {
	now := time.Now().UnixMilli()
	// 复现 duck.ai 前端在新会话里记录的 x-fe-signals 事件缓冲:
	// startNewChat_free -> action(trusted) -> initSwitchModel
	// 事件 delta 相对 start, end 是整个缓冲区的存活时长。
	// 对应 HAR 中第一条 chat 请求:
	// {"start":...,"events":[{"name":"startNewChat_free","delta":81},
	//  {"name":"action","delta":1933,"trusted":true},
	//  {"name":"initSwitchModel","delta":2031}],"end":6234}
	startChat := 40 + randInt63n(220)                // 40-260ms 点击新会话
	action := startChat + 800 + randInt63n(2600)     // 0.8-3.4s 后输入动作
	initSwitchModel := action + 40 + randInt63n(900) // 40-940ms 后模型初始化
	end := initSwitchModel + 600 + randInt63n(4200)  // 缓冲结束
	payload := map[string]interface{}{
		"start": now - end,
		"events": []map[string]interface{}{
			{"name": "startNewChat_free", "delta": startChat},
			{"name": "action", "delta": action, "trusted": true},
			{"name": "initSwitchModel", "delta": initSwitchModel},
		},
		"end": end,
	}
	body, _ := json.Marshal(payload)
	return base64.StdEncoding.EncodeToString(body)
}

// randInt63n returns a uniform random non-negative int64 in [0, n).
func randInt63n(n int64) int64 {
	if n <= 0 {
		return 0
	}
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return 0
	}
	var v int64
	for _, b := range buf {
		v = v<<8 | int64(b)
	}
	if v < 0 {
		v = -v
	}
	return v % n
}

func RandomHex(byteLength int) string {
	buffer := make([]byte, byteLength)
	if _, err := rand.Read(buffer); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(buffer)
}

func ResetXVQD() {
	Token.M.Lock()
	defer Token.M.Unlock()
	Token.Token = ""
	Token.Challenges = nil
}

func ReadResponseError(response *http.Response) error {
	var errorResponse map[string]interface{}
	if err := json.NewDecoder(response.Body).Decode(&errorResponse); err == nil {
		if detail, ok := errorResponse["detail"]; ok {
			return fmt.Errorf("%s: %v", response.Status, detail)
		}
		return fmt.Errorf("%s: %v", response.Status, errorResponse)
	}

	body, _ := io.ReadAll(response.Body)
	if len(body) == 0 {
		return fmt.Errorf("%s", response.Status)
	}
	return fmt.Errorf("%s: %s", response.Status, string(body))
}

func ReadResponseText(response *http.Response) string {
	return ReadStream(response.Body, time.Now(), nil).Text
}

// HandlerStats carries pre-computed input stats and timing start into the stream handler.
type HandlerStats struct {
	Start        time.Time
	PromptTokens int
	CachedTokens int
	Effort       string
}

func (result StreamResult) ChatCompletion(model string, stats HandlerStats) officialtypes.ChatCompletion {
	completion := officialtypes.NewChatCompletionFull(result.Text, model, int64(stats.PromptTokens), int64(result.OutputTokens),
		int64(stats.CachedTokens), result.TTFTMs, result.TotalMs, stats.Effort)
	message := &completion.Choices[0].Message
	message.ReasoningContent = result.Summary
	message.Annotations = result.Annotations
	message.Sources = result.Sources
	message.Parts = result.Parts
	completion.Choices[0].FinishReason = "stop"
	return completion
}

func Handler(c *gin.Context, response *http.Response, oldRequest duckgotypes.ApiRequest, stream bool, stats HandlerStats) StreamResult {
	var emit func(officialtypes.Delta) error
	if stream {
		c.Header("Content-Type", "text/event-stream")
		emit = func(delta officialtypes.Delta) error {
			chunk := officialtypes.NewChatCompletionChunkWithModel("", oldRequest.Model)
			chunk.Choices[0].Delta = delta
			_, err := c.Writer.WriteString("data: " + chunk.String() + "\n\n")
			c.Writer.Flush()
			return err
		}
	}
	result := ReadStream(response.Body, stats.Start, emit)
	if result.Err != nil {
		if !c.Writer.Written() {
			c.Header("Content-Type", "application/json")
			c.JSON(http.StatusBadGateway, gin.H{"error": "Duck.ai stream failed"})
		} else {
			c.Writer.WriteString("data: {\"error\":{\"message\":\"Duck.ai stream failed\"}}\n\n")
		}
		return result
	}
	if stream {
		stop := officialtypes.StopChunkWithModel("stop", oldRequest.Model)
		stop.Choices[0].Delta = officialtypes.Delta{Annotations: result.Annotations, Sources: result.Sources, Parts: result.Parts}
		c.Writer.WriteString("data: " + stop.String() + "\n\n")
		usage := officialtypes.UsageChunk(oldRequest.Model, stats.PromptTokens, result.OutputTokens, stats.CachedTokens,
			result.TTFTMs, result.TotalMs, stats.Effort)
		c.Writer.WriteString("data: " + usage.String() + "\n\n")
		c.Writer.Flush()
	}
	return result
}
