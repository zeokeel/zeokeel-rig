package mcp

// 宿主代收 OAuth 回调（浏览器与产品不在同一台机器）。
//
// rig 只监听回环地址的历史前提是"浏览器与本进程同机"。Web 网关把界面开在
// 局域网/公网地址上时，授权服务器的 302 打不到 127.0.0.1，所以 RedirectURI
// 允许是一个外部地址，由宿主把回调 URL 交回 HandleCallback。

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// externalOAuthClient 构造一个 RedirectURI 指向宿主的客户端。
func externalOAuthClient(t *testing.T, resource, redirectURI string) *OAuthClient {
	t.Helper()
	client, err := NewOAuthClient(OAuthConfig{
		ServerName:  "external",
		Resource:    resource,
		RedirectURI: redirectURI,
		TokenStore:  newMemoryTokenStore(),
		Timeout:     5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewOAuthClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestPrepareAcceptsAnExternalRedirectURI(t *testing.T) {
	as := newFakeAS(t)
	resource := newFakeMCP(t, as.server.URL)
	as.setResource(resource.server.URL)
	client := externalOAuthClient(t, resource.server.URL, "https://app.example.com/mcp/oauth/callback")

	flow, err := client.Prepare(context.Background())
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if flow.RedirectURI != "https://app.example.com/mcp/oauth/callback" {
		t.Fatalf("redirect = %q, want the host's address", flow.RedirectURI)
	}
	if flow.State == "" {
		t.Fatal("the flow carries no state for the host to route on")
	}
	// 授权 URL 里必须是宿主地址，否则授权服务器会把 code 送回回环端口。
	if !strings.Contains(flow.AuthURL, "redirect_uri=https%3A%2F%2Fapp.example.com%2Fmcp%2Foauth%2Fcallback") {
		t.Fatalf("authorization URL = %q, want the external redirect", flow.AuthURL)
	}
	client.Cancel(flow)
}

func TestHandleCallbackCompletesTheFlow(t *testing.T) {
	as := newFakeAS(t)
	resource := newFakeMCP(t, as.server.URL)
	as.setResource(resource.server.URL)
	client := externalOAuthClient(t, resource.server.URL, "https://app.example.com/mcp/oauth/callback")

	flow, err := client.Prepare(context.Background())
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	// 模拟授权服务器被访问：它记录 PKCE challenge 并 302 到宿主地址。
	// 不跟随跳转（那个地址是公网示例域名，本测试不解析它）。
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	response, err := noRedirect.Get(flow.AuthURL)
	if err != nil {
		t.Fatalf("authorize: %v", err)
	}
	response.Body.Close()
	if location := response.Header.Get("Location"); !strings.HasPrefix(location, "https://app.example.com/mcp/oauth/callback?") {
		t.Fatalf("redirect location = %q, want the host's callback", location)
	}

	// 授权服务器 302 到宿主地址：宿主把整条回调 URL 交回来。
	if err := client.HandleCallback(context.Background(),
		"https://app.example.com/mcp/oauth/callback?code=auth-code-1&state="+flow.State+"&iss="+url.QueryEscape(as.issuer())); err != nil {
		t.Fatalf("HandleCallback: %v", err)
	}
	status, err := client.Wait(context.Background(), flow)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if status.State != OAuthStateAuthorized {
		t.Fatalf("state = %q, want authorized", status.State)
	}
	data, found, err := client.cfg.TokenStore.Load(context.Background(), client.cfg.ServerName)
	if err != nil || !found || len(data) == 0 {
		t.Fatalf("token store = %q/%v/%v, want a stored token", data, found, err)
	}
}

func TestHandleCallbackRefusesAForeignState(t *testing.T) {
	as := newFakeAS(t)
	resource := newFakeMCP(t, as.server.URL)
	as.setResource(resource.server.URL)
	client := externalOAuthClient(t, resource.server.URL, "https://app.example.com/mcp/oauth/callback")
	flow, err := client.Prepare(context.Background())
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	err = client.HandleCallback(context.Background(),
		"https://app.example.com/mcp/oauth/callback?code=abc&state=not-the-flow-state")
	if err == nil || oauthErrorCode(t, err) != OAuthErrStateMismatch {
		t.Fatalf("error = %v, want a state mismatch", err)
	}
	client.Cancel(flow)
}

func TestHandleCallbackReportsAnAuthorizationError(t *testing.T) {
	as := newFakeAS(t)
	resource := newFakeMCP(t, as.server.URL)
	as.setResource(resource.server.URL)
	client := externalOAuthClient(t, resource.server.URL, "https://app.example.com/mcp/oauth/callback")
	flow, err := client.Prepare(context.Background())
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if err := client.HandleCallback(context.Background(),
		"https://app.example.com/mcp/oauth/callback?error=access_denied&state="+flow.State); err != nil {
		t.Fatalf("HandleCallback: %v", err)
	}
	if _, err := client.Wait(context.Background(), flow); err == nil {
		t.Fatal("Wait reported success for a denied authorization")
	}
}

func TestExternalRedirectURIValidation(t *testing.T) {
	for _, raw := range []string{
		"ftp://app.example.com/cb",
		"https://user:pass@app.example.com/cb",
		"https://app.example.com/cb?x=1",
		"https://app.example.com/cb#frag",
		"https:///cb",
		"http://127.0.0.1/cb", // 回环必须带端口
	} {
		if _, err := NewOAuthClient(OAuthConfig{
			ServerName: "x", Resource: "https://r", RedirectURI: raw, TokenStore: newMemoryTokenStore(),
		}); err == nil {
			t.Fatalf("redirect URI %q was accepted", raw)
		}
	}
}

// 回环模式仍然照旧（现有用例覆盖端口/路径规则），这里只钉"仍然不需要 HandleCallback"。
func TestLoopbackRedirectIsNotExternal(t *testing.T) {
	_, external, err := parseCallbackRedirect("http://127.0.0.1:7777/cb")
	if err != nil || external {
		t.Fatalf("loopback redirect: external=%v err=%v", external, err)
	}
	target, external, err := parseCallbackRedirect("https://app.example.com/cb")
	if err != nil || !external || target != "https://app.example.com/cb" {
		t.Fatalf("external redirect = %q/%v/%v", target, external, err)
	}
	_ = http.MethodGet
}
