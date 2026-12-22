package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func pkcePair(verifier string) (string, string) {
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

func newTestOAuthFixture(t *testing.T) (*OAuthServer, *ConfigStore, *TokenStore, *GeneratedClient, *httptest.Server, *time.Time) {
	t.Helper()
	dir := t.TempDir()
	cfgStore := NewConfigStore(dir)
	tokStore := NewTokenStore(dir)
	oauth := NewOAuthServer(cfgStore, tokStore)

	now := time.Now().UTC().Truncate(time.Second)
	oauth.nowFunc = func() time.Time { return now }

	mux := http.NewServeMux()
	oauth.RegisterRoutes(mux)
	mux.Handle("/mcp", oauth.RequireAuth()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})))

	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	if _, err := cfgStore.Enable(ts.URL, "127.0.0.1:0"); err != nil {
		t.Fatalf("enable failed: %v", err)
	}
	gen, err := cfgStore.AddClient("gemini", AddClientOptions{AllowAnyRedirect: true})
	if err != nil {
		t.Fatalf("add client failed: %v", err)
	}
	return oauth, cfgStore, tokStore, gen, ts, &now
}

func authorizeAndGetCode(t *testing.T, baseURL, clientID, redirectURI, challenge, state string) string {
	t.Helper()
	httpCli := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	u := baseURL + authorizePath + "?" + url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"state":                 {state},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}.Encode()
	resp, err := httpCli.Get(u)
	if err != nil {
		t.Fatalf("authorize GET failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("authorize status = %d, want 302; body=%s", resp.StatusCode, string(body))
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parse Location failed: %v", err)
	}
	if loc.Query().Get("state") != state {
		t.Fatalf("state mismatch: got %q want %q", loc.Query().Get("state"), state)
	}
	if loc.Query().Get("iss") != baseURL {
		t.Fatalf("iss mismatch: got %q want %q", loc.Query().Get("iss"), baseURL)
	}
	code := loc.Query().Get("code")
	if code == "" {
		t.Fatalf("missing code in redirect: %s", loc.String())
	}
	return code
}

func TestOAuth_MetadataEndpoints(t *testing.T) {
	_, cfgStore, _, _, ts, _ := newTestOAuthFixture(t)

	for _, p := range []string{prmMetadataPath, prmMCPMetadataPath} {
		resp, err := http.Get(ts.URL + p)
		if err != nil {
			t.Fatalf("GET %s failed: %v", p, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d", p, resp.StatusCode)
		}
		var meta map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&meta); err != nil {
			t.Fatalf("decode %s failed: %v", p, err)
		}
		if meta["resource"] != ts.URL+"/mcp" {
			t.Fatalf("unexpected resource: %v", meta["resource"])
		}
	}

	resp, err := http.Get(ts.URL + oauthMetadataPath)
	if err != nil {
		t.Fatalf("GET auth metadata failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET auth metadata status = %d", resp.StatusCode)
	}
	var asMeta map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&asMeta); err != nil {
		t.Fatalf("decode auth metadata failed: %v", err)
	}
	if asMeta["authorization_endpoint"] != ts.URL+authorizePath {
		t.Fatalf("unexpected authorization_endpoint: %v", asMeta["authorization_endpoint"])
	}
	if asMeta["token_endpoint"] != ts.URL+tokenPath {
		t.Fatalf("unexpected token_endpoint: %v", asMeta["token_endpoint"])
	}

	// 验证 public_url 修改后无需重启即时生效
	if _, err := cfgStore.Enable("https://new-mcp.example.com", "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	resp2, err := http.Get(ts.URL + oauthMetadataPath)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	var asMeta2 map[string]any
	_ = json.NewDecoder(resp2.Body).Decode(&asMeta2)
	if asMeta2["issuer"] != "https://new-mcp.example.com" {
		t.Fatalf("expected hot-reloaded issuer, got %v", asMeta2["issuer"])
	}
}

func TestOAuth_FullFlowRefreshRevokeAndHotRemoval(t *testing.T) {
	oauth, cfgStore, tokStore, gen, ts, now := newTestOAuthFixture(t)
	redirectURI := "https://gemini.google.com/oauth/callback"

	// 1. 未授权访问 /mcp 必须返回 401 且包含 resource_metadata
	unauthResp, err := http.Post(ts.URL+"/mcp", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", unauthResp.StatusCode)
	}
	if !strings.Contains(unauthResp.Header.Get("WWW-Authenticate"), "resource_metadata=") {
		t.Fatalf("missing resource_metadata in WWW-Authenticate: %q", unauthResp.Header.Get("WWW-Authenticate"))
	}

	// 2. Authorization Code + PKCE S256 (client_secret_post)
	verifier, challenge := pkcePair("abcdefghijklmnopqrstuvwxyz0123456789_ABCDEFGHIJ")
	code := authorizeAndGetCode(t, ts.URL, gen.ClientID, redirectURI, challenge, "st-123")

	tokResp, err := http.PostForm(ts.URL+tokenPath, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"client_id":     {gen.ClientID},
		"client_secret": {gen.ClientSecret},
		"code_verifier": {verifier},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer tokResp.Body.Close()
	if tokResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(tokResp.Body)
		t.Fatalf("token exchange status=%d body=%s", tokResp.StatusCode, string(b))
	}
	if tokResp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", tokResp.Header.Get("Cache-Control"))
	}
	var tokPayload struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		TokenType    string `json:"token_type"`
		ExpiresIn    int    `json:"expires_in"`
	}
	if err := json.NewDecoder(tokResp.Body).Decode(&tokPayload); err != nil {
		t.Fatal(err)
	}
	if tokPayload.AccessToken == "" || tokPayload.RefreshToken == "" || tokPayload.TokenType != "Bearer" {
		t.Fatalf("unexpected token payload: %+v", tokPayload)
	}

	// 校验落盘 mcp_tokens.json 不包含明文 token
	rawTokens, err := os.ReadFile(tokStore.Path())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawTokens), tokPayload.AccessToken) || strings.Contains(string(rawTokens), tokPayload.RefreshToken) {
		t.Fatal("plaintext oauth token leaked into mcp_tokens.json")
	}

	// 3. 重放同一个 code 必须失败
	replayResp, err := http.PostForm(ts.URL+tokenPath, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"client_id":     {gen.ClientID},
		"client_secret": {gen.ClientSecret},
		"code_verifier": {verifier},
	})
	if err != nil {
		t.Fatal(err)
	}
	replayResp.Body.Close()
	if replayResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on code replay, got %d", replayResp.StatusCode)
	}

	// 4. 带 access_token 访问 /mcp 成功
	callMCP := func(token string) int {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if st := callMCP(tokPayload.AccessToken); st != http.StatusOK {
		t.Fatalf("expected 200 with valid token, got %d", st)
	}

	// 5. Refresh Token 轮换（使用 client_secret_basic）
	req, _ := http.NewRequest(http.MethodPost, ts.URL+tokenPath, strings.NewReader(url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {tokPayload.RefreshToken},
	}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(gen.ClientID, gen.ClientSecret)
	refResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer refResp.Body.Close()
	if refResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(refResp.Body)
		t.Fatalf("refresh failed: %d %s", refResp.StatusCode, string(b))
	}
	var rotated struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	_ = json.NewDecoder(refResp.Body).Decode(&rotated)

	// 旧 access_token 立即失效，新 access_token 可用
	if st := callMCP(tokPayload.AccessToken); st != http.StatusUnauthorized {
		t.Fatalf("old access token should be revoked after rotation, got %d", st)
	}
	if st := callMCP(rotated.AccessToken); st != http.StatusOK {
		t.Fatalf("rotated access token should work, got %d", st)
	}

	// 6. access_token 过期后返回 401
	*now = now.Add(accessTokenTTL + time.Second)
	if st := callMCP(rotated.AccessToken); st != http.StatusUnauthorized {
		t.Fatalf("expired access token should return 401, got %d", st)
	}

	// 重新签发一个 token 用于测试 client remove 热吊销
	*now = now.Add(-accessTokenTTL)
	code2 := authorizeAndGetCode(t, ts.URL, gen.ClientID, redirectURI, challenge, "st-2")
	tResp2, err := http.PostForm(ts.URL+tokenPath, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code2},
		"redirect_uri":  {redirectURI},
		"client_id":     {gen.ClientID},
		"client_secret": {gen.ClientSecret},
		"code_verifier": {verifier},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer tResp2.Body.Close()
	var tok2 struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.NewDecoder(tResp2.Body).Decode(&tok2)
	if st := callMCP(tok2.AccessToken); st != http.StatusOK {
		t.Fatalf("expected 200 for tok2, got %d", st)
	}

	// 7. 跨客户端吊销必须无效
	genOther, err := cfgStore.AddClient("other", AddClientOptions{AllowAnyRedirect: true})
	if err != nil {
		t.Fatal(err)
	}
	revOther, err := http.PostForm(ts.URL+revokePath, url.Values{
		"token":         {tok2.AccessToken},
		"client_id":     {genOther.ClientID},
		"client_secret": {genOther.ClientSecret},
	})
	if err != nil {
		t.Fatal(err)
	}
	revOther.Body.Close()
	if revOther.StatusCode != http.StatusOK {
		t.Fatalf("RFC 7009 revoke should return 200, got %d", revOther.StatusCode)
	}
	if st := callMCP(tok2.AccessToken); st != http.StatusOK {
		t.Fatal("other client must not be able to revoke foreign token")
	}

	// 7.5 mcp.json 瞬时损坏/不可读时 verifyBearerToken 返回错误，但绝不能误删已有 token；恢复后 token 立即可用
	origCfg, err := os.ReadFile(cfgStore.Path())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgStore.Path(), []byte("{corrupted"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := oauth.verifyBearerToken(context.Background(), tok2.AccessToken, nil); err == nil {
		t.Fatal("expected verifyBearerToken error while config corrupted")
	}
	if err := os.WriteFile(cfgStore.Path(), origCfg, 0600); err != nil {
		t.Fatal(err)
	}
	if st := callMCP(tok2.AccessToken); st != http.StatusOK {
		t.Fatalf("valid token must survive transient config read/parse error, got %d", st)
	}

	// 8. 移除客户端后其已有 token 免重启即时失效
	if _, _, err := cfgStore.RemoveClient(gen.ClientID); err != nil {
		t.Fatal(err)
	}
	if st := callMCP(tok2.AccessToken); st != http.StatusUnauthorized {
		t.Fatalf("token of removed client must return 401 immediately, got %d", st)
	}
}

func TestOAuth_SecurityRejections(t *testing.T) {
	oauth, cfgStore, _, gen, ts, now := newTestOAuthFixture(t)
	httpCli := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	verifier, challenge := pkcePair("abcdefghijklmnopqrstuvwxyz0123456789_ABCDEFGHIJ")
	redirectURI := "https://gemini.google.com/callback"

	// 1. 危险 redirect_uri
	badRedirects := []string{
		"",
		"http://evil.example.com/cb",
		"javascript:alert(1)",
		"https://user:pass@gemini.google.com/cb",
		"https://gemini.google.com/cb#frag",
	}
	for _, ruri := range badRedirects {
		u := ts.URL + authorizePath + "?" + url.Values{
			"response_type":         {"code"},
			"client_id":             {gen.ClientID},
			"redirect_uri":          {ruri},
			"code_challenge":        {challenge},
			"code_challenge_method": {"S256"},
		}.Encode()
		resp, err := httpCli.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("redirect_uri %q expected 400, got %d", ruri, resp.StatusCode)
		}
	}

	// 2. 缺失或 plain PKCE 必须被重定向错误拒绝
	for _, method := range []string{"", "plain"} {
		u := ts.URL + authorizePath + "?" + url.Values{
			"response_type":         {"code"},
			"client_id":             {gen.ClientID},
			"redirect_uri":          {redirectURI},
			"code_challenge":        {challenge},
			"code_challenge_method": {method},
		}.Encode()
		resp, err := httpCli.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		loc, _ := url.Parse(resp.Header.Get("Location"))
		if resp.StatusCode != http.StatusFound || loc.Query().Get("error") == "" {
			t.Errorf("PKCE method %q expected error redirect, got status=%d loc=%s", method, resp.StatusCode, resp.Header.Get("Location"))
		}
	}

	// 3. 错误 code_verifier 失败且 code 被销毁
	code := authorizeAndGetCode(t, ts.URL, gen.ClientID, redirectURI, challenge, "s")
	badVerifierResp, err := http.PostForm(ts.URL+tokenPath, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"client_id":     {gen.ClientID},
		"client_secret": {gen.ClientSecret},
		"code_verifier": {"wrong_verifier_0123456789_0123456789_0123456789"},
	})
	if err != nil {
		t.Fatal(err)
	}
	badVerifierResp.Body.Close()
	if badVerifierResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on bad verifier, got %d", badVerifierResp.StatusCode)
	}
	retryGood, err := http.PostForm(ts.URL+tokenPath, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"client_id":     {gen.ClientID},
		"client_secret": {gen.ClientSecret},
		"code_verifier": {verifier},
	})
	if err != nil {
		t.Fatal(err)
	}
	retryGood.Body.Close()
	if retryGood.StatusCode != http.StatusBadRequest {
		t.Fatalf("code must be invalidated after failed attempt, got %d", retryGood.StatusCode)
	}

	// 4. 错误 secret / 跨 client 窃取 code / 同时提供 Basic 和 Form 凭证
	gen2, err := cfgStore.AddClient("other-app", AddClientOptions{AllowAnyRedirect: true})
	if err != nil {
		t.Fatal(err)
	}
	code2 := authorizeAndGetCode(t, ts.URL, gen.ClientID, redirectURI, challenge, "s2")
	reqDual, _ := http.NewRequest(http.MethodPost, ts.URL+tokenPath, strings.NewReader(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code2},
		"redirect_uri":  {redirectURI},
		"client_id":     {gen.ClientID},
		"client_secret": {gen.ClientSecret},
		"code_verifier": {verifier},
	}.Encode()))
	reqDual.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqDual.SetBasicAuth(gen.ClientID, gen.ClientSecret)
	respDual, err := http.DefaultClient.Do(reqDual)
	if err != nil {
		t.Fatal(err)
	}
	respDual.Body.Close()
	if respDual.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 when both Basic and form credentials sent, got %d", respDual.StatusCode)
	}

	stealResp, err := http.PostForm(ts.URL+tokenPath, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code2},
		"redirect_uri":  {redirectURI},
		"client_id":     {gen2.ClientID},
		"client_secret": {gen2.ClientSecret},
		"code_verifier": {verifier},
	})
	if err != nil {
		t.Fatal(err)
	}
	stealResp.Body.Close()
	if stealResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 when stealing another client's code, got %d", stealResp.StatusCode)
	}

	// 5. 过期 code
	code3 := authorizeAndGetCode(t, ts.URL, gen.ClientID, redirectURI, challenge, "s3")
	*now = now.Add(authCodeTTL + time.Second)
	expResp, err := http.PostForm(ts.URL+tokenPath, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code3},
		"redirect_uri":  {redirectURI},
		"client_id":     {gen.ClientID},
		"client_secret": {gen.ClientSecret},
		"code_verifier": {verifier},
	})
	if err != nil {
		t.Fatal(err)
	}
	expResp.Body.Close()
	if expResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for expired code, got %d", expResp.StatusCode)
	}

	// 6. redirect_uris 白名单精确匹配（防 Open Redirect）
	genPinned, err := cfgStore.AddClient("pinned-app", AddClientOptions{RedirectURIs: []string{"https://gemini.google.com/exact-cb"}})
	if err != nil {
		t.Fatal(err)
	}
	uMismatch := ts.URL + authorizePath + "?" + url.Values{
		"response_type":         {"code"},
		"client_id":             {genPinned.ClientID},
		"redirect_uri":          {"https://evil.example.com/steal"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}.Encode()
	mismatchResp, err := httpCli.Get(uMismatch)
	if err != nil {
		t.Fatal(err)
	}
	mismatchResp.Body.Close()
	if mismatchResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for unregistered redirect_uri, got %d", mismatchResp.StatusCode)
	}
	_ = authorizeAndGetCode(t, ts.URL, genPinned.ClientID, "https://gemini.google.com/exact-cb", challenge, "pin-ok")

	// 7. resource (RFC 8707) 与 scope 校验
	for _, tc := range []struct {
		name     string
		resource string
		scope    string
		wantErr  string
	}{
		{"bad resource", "https://other.example.com/mcp", "mcp", "invalid_target"},
		{"bad scope", ts.URL + "/mcp", "admin", "invalid_scope"},
	} {
		uBad := ts.URL + authorizePath + "?" + url.Values{
			"response_type":         {"code"},
			"client_id":             {gen.ClientID},
			"redirect_uri":          {redirectURI},
			"resource":              {tc.resource},
			"scope":                 {tc.scope},
			"code_challenge":        {challenge},
			"code_challenge_method": {"S256"},
		}.Encode()
		resp, err := httpCli.Get(uBad)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		loc, _ := url.Parse(resp.Header.Get("Location"))
		if resp.StatusCode != http.StatusFound || loc.Query().Get("error") != tc.wantErr {
			t.Errorf("%s: expected redirect error=%q, got status=%d loc=%s", tc.name, tc.wantErr, resp.StatusCode, resp.Header.Get("Location"))
		}
	}

	// 8. Per-client pending code 上限防护 (429，且不阻塞其他客户端)
	oauth.codeMu.Lock()
	for i := 0; i < maxPendingCodesPerClient; i++ {
		oauth.codes[fmt.Sprintf("fill-%d", i)] = authCodeEntry{clientID: gen.ClientID, expiresAt: now.Add(time.Minute)}
	}
	oauth.codeMu.Unlock()

	u := ts.URL + authorizePath + "?" + url.Values{
		"response_type":         {"code"},
		"client_id":             {gen.ClientID},
		"redirect_uri":          {redirectURI},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}.Encode()
	floodResp, err := httpCli.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	floodResp.Body.Close()
	if floodResp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 when per-client pending auth codes exhausted, got %d", floodResp.StatusCode)
	}
	// 其他客户端不受单个 client_id 洪泛影响
	_ = authorizeAndGetCode(t, ts.URL, gen2.ClientID, redirectURI, challenge, "not-blocked")
}

func TestOAuth_AuditRegressions(t *testing.T) {
	oauth, cfgStore, tokStore, gen, ts, now := newTestOAuthFixture(t)

	// P1-1: 0 字节 mcp.json 绝不能触发级联清空活跃 token
	acc, _, _, err := tokStore.IssuePair(gen.ClientID, "mcp", "", *now)
	if err != nil {
		t.Fatal(err)
	}
	origCfg, err := os.ReadFile(cfgStore.Path())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgStore.Path(), []byte(""), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := oauth.verifyBearerToken(context.Background(), acc, httptest.NewRequest(http.MethodPost, "/mcp", nil)); err == nil {
		t.Fatal("expected error when mcp.json is 0 bytes")
	}
	if err := os.WriteFile(cfgStore.Path(), origCfg, 0600); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := tokStore.LookupAccessToken(acc, *now); err != nil || !ok {
		t.Fatalf("token must survive transient 0-byte mcp.json, ok=%v err=%v", ok, err)
	}

	// P1-2: trusted_proxies 生效才读取 X-Forwarded-For；未配置时忽略伪造头
	reqUnconfigured := httptest.NewRequest(http.MethodGet, authorizePath, nil)
	reqUnconfigured.RemoteAddr = "172.19.0.2:12345"
	reqUnconfigured.Header.Set("X-Forwarded-For", "1.2.3.4")
	if got := oauth.resolveClientIP(reqUnconfigured); got != "172.19.0.2" {
		t.Fatalf("must ignore XFF without trusted_proxies, got %q", got)
	}
	if _, err := cfgStore.file.Update(func(c *Config) (bool, error) {
		c.TrustedProxies = []string{"172.19.0.0/16"}
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := oauth.resolveClientIP(reqUnconfigured); got != "1.2.3.4" {
		t.Fatalf("expected XFF IP when proxy is trusted, got %q", got)
	}
	// 非信任来源仍忽略伪造头
	reqSpoof := httptest.NewRequest(http.MethodGet, authorizePath, nil)
	reqSpoof.RemoteAddr = "8.8.8.8:12345"
	reqSpoof.Header.Set("X-Forwarded-For", "1.2.3.4")
	if got := oauth.resolveClientIP(reqSpoof); got != "8.8.8.8" {
		t.Fatalf("must ignore XFF from untrusted source, got %q", got)
	}

	// P1-3: 未登记 redirect_uris 且未设置 allow_any_redirect 的旧记录必须被 authorize 拒绝
	legacyID := "cw_legacy_no_redirect"
	legacySecret := "legacy-secret-1234567890"
	if _, err := cfgStore.file.Update(func(c *Config) (bool, error) {
		c.Clients[legacyID] = ClientRecord{
			Label:      "legacy",
			SecretHash: HashSecret(legacySecret),
			CreatedAt:  time.Now().UTC(),
		}
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	_, challenge := pkcePair("0123456789abcdefghijklmnopqrstuvwxyz_ABCDEFGH")
	uLegacy := ts.URL + authorizePath + "?" + url.Values{
		"response_type":         {"code"},
		"client_id":             {legacyID},
		"redirect_uri":          {"https://evil.example.com/cb"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}.Encode()
	lResp, err := http.Get(uLegacy)
	if err != nil {
		t.Fatal(err)
	}
	lResp.Body.Close()
	if lResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for client with no redirect_uri and allow_any_redirect=false, got %d", lResp.StatusCode)
	}

	// P1-4: /oauth/revoke 在持久化损坏失败时必须返回 500 而非 200
	origTokens, err := os.ReadFile(tokStore.Path())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokStore.Path(), []byte("{corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	revFail, err := http.PostForm(ts.URL+revokePath, url.Values{
		"token":         {acc},
		"client_id":     {gen.ClientID},
		"client_secret": {gen.ClientSecret},
	})
	if err != nil {
		t.Fatal(err)
	}
	revFail.Body.Close()
	if revFail.StatusCode != http.StatusInternalServerError {
		t.Fatalf("expected 500 when revoke persistence fails, got %d", revFail.StatusCode)
	}
	if err := os.WriteFile(tokStore.Path(), origTokens, 0600); err != nil {
		t.Fatal(err)
	}

	// P2: Refresh Token 重放检测吊销整族活跃令牌
	_, ref1, _, err := tokStore.IssuePair(gen.ClientID, "mcp", "", *now)
	if err != nil {
		t.Fatal(err)
	}
	acc2, ref2, _, _, ok, err := tokStore.RotatePair(gen.ClientID, ref1, *now)
	if err != nil || !ok {
		t.Fatalf("first rotation failed: ok=%v err=%v", ok, err)
	}
	// 重放旧 ref1 必须失败并连带吊销 acc2/ref2
	if _, _, _, _, ok, err := tokStore.RotatePair(gen.ClientID, ref1, *now); err != nil || ok {
		t.Fatalf("expected replayed refresh token to fail, ok=%v err=%v", ok, err)
	}
	if _, active, err := tokStore.LookupAccessToken(acc2, *now); err != nil || active {
		t.Fatalf("expected active descendant access token revoked after replay, active=%v err=%v", active, err)
	}
	if _, _, _, _, ok, err := tokStore.RotatePair(gen.ClientID, ref2, *now); err != nil || ok {
		t.Fatalf("expected active descendant refresh token revoked after replay, ok=%v err=%v", ok, err)
	}

	// P2: 单客户端 token 对数上限
	for i := 0; i < maxTokenPairsPerClient+5; i++ {
		if _, _, _, err := tokStore.IssuePair(gen.ClientID, "mcp", "", now.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	allToks, err := tokStore.file.Read()
	if err != nil {
		t.Fatal(err)
	}
	refCount := 0
	for _, tok := range allToks {
		if tok.ClientID == gen.ClientID && tok.Kind == tokenKindRefresh {
			refCount++
		}
	}
	if refCount > maxTokenPairsPerClient {
		t.Fatalf("expected refresh pairs capped at %d, got %d", maxTokenPairsPerClient, refCount)
	}
}
