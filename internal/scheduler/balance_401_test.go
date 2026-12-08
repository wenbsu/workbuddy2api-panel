package scheduler

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wenbsu/workbuddy2api-panel/internal/auth"
	"github.com/wenbsu/workbuddy2api-panel/internal/pool"
	"github.com/wenbsu/workbuddy2api-panel/internal/upstream"
)

// healFake 假上游：余额端点恒 401；refresh 端点按 account 返回 12153 或新 token。
type healFake struct {
	mu         sync.Mutex
	refresh    int
	probe      int
	sessionDie bool
	dieMsg     string
}

func (f *healFake) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/v2/plugin/auth/token/refresh") {
			f.refresh++
			if f.sessionDie {
				msg := f.dieMsg
				if msg == "" {
					msg = "Offline user session not found"
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"code":12153,"msg":%q}`, msg)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"code":0,"data":{"accessToken":"at-new","refreshToken":"rt-new","expiresIn":5184000}}`)
			return
		}
		f.probe++
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func healScheduler(t *testing.T, srvURL string, a *auth.Auth) *Scheduler {
	t.Helper()
	up := &upstream.Client{HTTP: &http.Client{}, ChatBaseCN: srvURL, BillingBaseCN: srvURL, WebBaseCN: srvURL}
	p := pool.New("")
	p.Add(a)
	return New(Config{Pool: p, Upstream: up})
}

// refresh 回 12153 = 会话真死：401 必须计入 session dead（3 次达阈禁用）。
func TestBalanceProbe401RefreshSaysSessionDead(t *testing.T) {
	f := &healFake{sessionDie: true}
	srv := f.server(t)
	a := &auth.Auth{UID: "u1", AccessToken: "at-old", RefreshToken: "rt-1", ExpiresAt: 1}
	s := healScheduler(t, srv.URL, a)

	s.RunBalanceRefreshNow()
	st, _ := s.cfg.Pool.Status("u1")
	if st.SessionDeadFails != 1 {
		t.Fatalf("session dead 计数=%d want 1（面板要靠它打「疑似登录失效」）", st.SessionDeadFails)
	}
	if st.Disabled {
		t.Fatal("一次不该直接禁用（阈值为连续计数）")
	}
	if f.refresh != 1 {
		t.Fatalf("refresh 调用=%d want 1", f.refresh)
	}
}

// refresh 成功 = 会话仍活（降级 token）：换新 token、清计数、不判死；
// 且 30 分钟内再探测不许重复刷新。
func TestBalanceProbe401RefreshOKIsDegradedToken(t *testing.T) {
	f := &healFake{}
	srv := f.server(t)
	a := &auth.Auth{UID: "u1", AccessToken: "at-old", RefreshToken: "rt-1", ExpiresAt: 1}
	s := healScheduler(t, srv.URL, a)

	s.RunBalanceRefreshNow()
	st, _ := s.cfg.Pool.Status("u1")
	if st.SessionDeadFails != 0 || st.Disabled {
		t.Fatalf("refresh 成功说明会话仍活，不该计罚: %+v", st)
	}
	if got := a.AccessTokenValue(); got != "at-new" {
		t.Fatalf("accessToken=%q want at-new（求证顺手换新 token）", got)
	}
	if f.refresh != 1 {
		t.Fatalf("refresh 调用=%d want 1", f.refresh)
	}
	s.RunBalanceRefreshNow()
	if f.refresh != 1 {
		t.Fatalf("退避窗口内 refresh 调用=%d want 1（避免每轮轮换 RT）", f.refresh)
	}
	if f.probe != 2 {
		t.Fatalf("余额探测=%d want 2（退避只挡 refresh，不挡探测）", f.probe)
	}
}

// 非 401 不参与求证。
func TestBalanceProbeNonAuthDoesNotRefresh(t *testing.T) {
	f := &healFake{}
	srv := f.server(t)
	a := &auth.Auth{UID: "u1", AccessToken: "at-old", RefreshToken: "rt-1", ExpiresAt: 1}
	s := healScheduler(t, srv.URL, a)

	for _, err := range []error{
		&upstream.Error{Kind: upstream.ErrUpstreamBusy, Status: http.StatusInternalServerError, Msg: "boom"},
		&upstream.Error{Kind: upstream.ErrSoftRate, Status: http.StatusTooManyRequests, Msg: "429 rate limit"},
		&upstream.Error{Kind: upstream.ErrClient, Status: http.StatusForbidden, Msg: "forbidden"},
	} {
		s.noteBalanceAuthFailure(a, "u1", err)
	}
	if f.refresh != 0 {
		t.Fatalf("非 401 不该触发 refresh 求证，实际 %d 次", f.refresh)
	}
	if st, _ := s.cfg.Pool.Status("u1"); st.SessionDeadFails != 0 {
		t.Fatalf("非 401 不该计入 session dead: %+v", st)
	}
}

// 退避只记账「成功求证」：真死号必须每轮都试。
func TestAuthHealBackoffOnlyOnSuccess(t *testing.T) {
	s := New(Config{})
	if !s.allowAuthHeal("u1") {
		t.Fatal("首次应允许求证")
	}
	s.noteAuthHeal("u1")
	if s.allowAuthHeal("u1") {
		t.Fatal("成功后应进入退避窗口")
	}
	s.authHealMu.Lock()
	s.authHealAt["u1"] = time.Now().Add(-authHealBackoff - time.Minute)
	s.authHealMu.Unlock()
	if !s.allowAuthHeal("u1") {
		t.Fatal("窗口过期后应恢复求证")
	}
	if !s.allowAuthHeal("u2") {
		t.Fatal("不同账号互不影响")
	}
}

// 12153 文案本地化（不含英文 marker）时也必须判死。
func TestBalanceProbe401SessionDeadLocalizedMessage(t *testing.T) {
	f := &healFake{sessionDie: true, dieMsg: "会话已失效，请重新登录"}
	srv := f.server(t)
	a := &auth.Auth{UID: "u1", AccessToken: "at-old", RefreshToken: "rt-1", ExpiresAt: 1}
	s := healScheduler(t, srv.URL, a)

	s.RunBalanceRefreshNow()
	if st, _ := s.cfg.Pool.Status("u1"); st.SessionDeadFails != 1 {
		t.Fatalf("本地化 12153 文案也必须判死，session dead 计数=%d want 1", st.SessionDeadFails)
	}
}
