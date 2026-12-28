package duckgo

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"aurora/httpclient"
	duckgotypes "aurora/typings/duckgo"
)

type fakeDuckClient struct {
	statusCalls atomic.Int32
	chatCalls   atomic.Int32
	chatHeader  http.Header
	statusChall string
}

func (c *fakeDuckClient) SetProxy(string) error { return nil }

func (c *fakeDuckClient) Request(method httpclient.HttpMethod, url string, headers httpclient.AuroraHeaders, cookies []*http.Cookie, body io.Reader) (*http.Response, error) {
	h := make(http.Header)
	switch {
	case strings.Contains(url, "/duckchat/v1/status"):
		c.statusCalls.Add(1)
		h.Set("x-vqd-hash-1", c.statusChall)
		return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	case strings.Contains(url, "/duckchat/v1/chat"):
		c.chatCalls.Add(1)
		for k, v := range c.chatHeader {
			h[k] = v
		}
		return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(strings.NewReader("data: [DONE]\n\n"))}, nil
	default:
		// InitFEVersion 的首页请求, 返回不含版本标记的 HTML 即可 (失败会被忽略)
		return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(strings.NewReader("<html></html>"))}, nil
	}
}

func TestInitXVQDUsesStoredChallengeAndFetchesPerCall(t *testing.T) {
	ResetXVQD()
	client := &fakeDuckClient{statusChall: vqdV5Challenge}

	// 1. 有响应头留下的挑战时直接消费, 不请求 /status
	StoreVQDChallenge(vqdV5Challenge)
	if _, err := InitXVQD(client, ""); err != nil {
		t.Fatalf("InitXVQD stored challenge: %v", err)
	}
	if got := client.statusCalls.Load(); got != 0 {
		t.Fatalf("status calls = %d, want 0 when challenge was stored", got)
	}

	// 2. 没有待用挑战时回 /status 领取新 token
	if _, err := InitXVQD(client, ""); err != nil {
		t.Fatalf("InitXVQD status fetch: %v", err)
	}
	if got := client.statusCalls.Load(); got != 1 {
		t.Fatalf("status calls = %d, want 1", got)
	}

	// 3. 并发调用各自领取独立 token, 每个都单独回 /status, 不再共享同一个缓存
	ResetXVQD()
	before := client.statusCalls.Load()
	var wg sync.WaitGroup
	var failures atomic.Int32
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := InitXVQD(client, ""); err != nil {
				failures.Add(1)
			}
		}()
	}
	wg.Wait()
	if failures.Load() != 0 {
		t.Fatalf("concurrent InitXVQD failures = %d", failures.Load())
	}
	if got := client.statusCalls.Load() - before; got != 6 {
		t.Fatalf("concurrent status calls = %d, want 6 (one per caller)", got)
	}
}

func TestPOSTconversationStoresNextChallenge(t *testing.T) {
	ResetXVQD()
	client := &fakeDuckClient{statusChall: vqdV5Challenge}
	client.chatHeader = http.Header{"X-Vqd-Hash-1": {vqdV5Challenge}}

	token, err := InitXVQD(client, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := client.statusCalls.Load(); got != 1 {
		t.Fatalf("status calls = %d, want 1", got)
	}

	req := duckgotypes.NewApiRequest("gpt-6-luna")
	req.AddMessage("user", "hi")
	resp, err := POSTconversation(client, req, token, "")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if client.chatCalls.Load() != 1 {
		t.Fatalf("chat calls = %d, want 1", client.chatCalls.Load())
	}

	// 响应头里的挑战应被保存, 下一次 InitXVQD 直接消费它, 不再请求 /status
	if _, err := InitXVQD(client, ""); err != nil {
		t.Fatal(err)
	}
	if got := client.statusCalls.Load(); got != 1 {
		t.Fatalf("status calls after response challenge = %d, want 1", got)
	}
}
