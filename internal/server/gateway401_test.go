package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/wenbsu/workbuddy2api-panel/internal/auth"
	"github.com/wenbsu/workbuddy2api-panel/internal/upstream"
)

// 网关 401 的误杀防护：先 refresh 验证，再决定是否计 session dead。
const gateway401HTML = "<html>\r\n<head><title>401 Authorization Required</title></head>\r\n" +
	"<body><center><h1>401 Authorization Required</h1></center>" +
	"<hr><center>openresty</center></body></html>"

// refreshAwareUpstream 记录上游收到的请求类型（chat / refresh），并分别给出响应。
type refreshAwareUpstream struct {
	mu        sync.Mutex
	chatN     int
	refreshN  int
	refreshOK bool
}

func (u *refreshAwareUpstream) client() *upstream.Client {
	return &upstream.Client{
		ChatBaseCN: "https://fake-upstream.test",
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			u.mu.Lock()
			isRefresh := strings.Contains(r.URL.Path, "/refresh")
			if isRefresh {
				u.refreshN++
			} else {
				u.chatN++
			}
			ok := u.refreshOK
			u.mu.Unlock()

			reply := func(status int, ct, body string) (*http.Response, error) {
				return &http.Response{
					StatusCode: status,
					Header:     http.Header{"Content-Type": []string{ct}},
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			}
			if isRefresh {
				if ok {
					return reply(200, "application/json", `{"code":0,"data":{"accessToken":"new-at","refreshToken":"new-rt","expiresIn":7200}}`)
				}
				return reply(400, "application/json", `{"error":"invalid_grant"}`)
			}
			return reply(401, "text/html", gateway401HTML)
		})},
	}
}

func (u *refreshAwareUpstream) counts() (chat, refresh int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.chatN, u.refreshN
}

func newGateway401Handler(u *refreshAwareUpstream) *Handler {
	p := testPoolWith(&auth.Auth{
		UID: "gw1", AccessToken: "at-gw1", RefreshToken: "rt-gw1", ExpiresAt: 9999999999,
	})
	return NewHandler(Config{Pool: p, Upstream: u.client(), MaxRotate: 1})
}

func doGateway401Chat(h *Handler, model string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// TestGateway401TransientNotDisabled ⭐ 核心：refresh 成功 → 401 判为瞬时拦截，
// 不得禁用账号。
func TestGateway401TransientNotDisabled(t *testing.T) {
	up := &refreshAwareUpstream{refreshOK: true}
	h := newGateway401Handler(up)
	const uid = "gw1"

	for i := 0; i < 3; i++ {
		doGateway401Chat(h, "glm-5.2")
	}

	if st, ok := h.cfg.Pool.Status(uid); ok && st.Disabled {
		t.Fatalf("refresh 成功时不应禁用账号（第 %d 次 401 后已被禁用）", up.chatN)
	}
	if _, refreshN := up.counts(); refreshN == 0 {
		t.Fatal("未观察到 refresh 验证请求 —— 说明 401 分支没走 VerifySessionByRefresh")
	}
}

// TestGateway401RealDeadStillDisables refresh 也失败 → token 确实失效，
// 连续达阈值仍应禁用。
func TestGateway401RealDeadStillDisables(t *testing.T) {
	up := &refreshAwareUpstream{refreshOK: false}
	h := newGateway401Handler(up)
	const uid = "gw1"

	for i := 0; i < 3; i++ {
		doGateway401Chat(h, "glm-5.2")
	}

	st, ok := h.cfg.Pool.Status(uid)
	if !ok {
		t.Fatal("账号应仍在池中（禁用不等于删除）")
	}
	if !st.Disabled {
		t.Fatalf("refresh 也失败时，连续 3 次 401 应禁用账号，实际 disabled=%v", st.Disabled)
	}
}
