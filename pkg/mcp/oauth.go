package mcp

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"cworker/pkg/protocol"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

const (
	authCodeTTL               = 60 * time.Second
	accessTokenTTL            = 1 * time.Hour
	refreshTokenTTL           = 30 * 24 * time.Hour
	maxPendingCodes           = 256
	maxPendingCodesPerClient  = 16
	maxOAuthFormBytes         = 64 * 1024
	rateLimitWindow           = 1 * time.Minute
	maxAuthRequestsPerWindow  = 60
	tokenTypeBearer           = "Bearer"
	tokenKindAccess           = "access"
	tokenKindRefresh          = "refresh"
	defaultOAuthScope         = "mcp"
	oauthMetadataPath         = "/.well-known/oauth-authorization-server"
	prmMetadataPath           = "/.well-known/oauth-protected-resource"
	prmMCPMetadataPath        = "/.well-known/oauth-protected-resource/mcp"
	authorizePath             = "/oauth/authorize"
	tokenPath                 = "/oauth/token"
	revokePath                = "/oauth/revoke"
)

type authCodeEntry struct {
	clientID      string
	redirectURI   string
	codeChallenge string
	resource      string
	scope         string
	expiresAt     time.Time
}

type storedToken struct {
	ClientID  string    `json:"client_id"`
	Kind      string    `json:"kind"` // "access" or "refresh"
	Scope     string    `json:"scope"`
	Resource  string    `json:"resource,omitempty"`
	PairHash  string    `json:"pair_hash,omitempty"` // 关联的另一个 token hash，用于轮换/级联吊销
	ExpiresAt time.Time `json:"expires_at"`
}

// TokenStore 持久化已签发 OAuth Token 的 SHA-256 哈希（绝不落盘明文）
type TokenStore struct {
	file *jsonFileStore[map[string]storedToken]
}

// DefaultTokensPath 返回指定 dataDir 下的 mcp_tokens.json 路径
func DefaultTokensPath(dataDir string) string {
	return filepath.Join(dataDir, protocol.MCPTokensFileName)
}

// NewTokenStore 创建 OAuth Token 哈希存储
func NewTokenStore(dataDir string) *TokenStore {
	return &TokenStore{
		file: newJSONFileStore(
			DefaultTokensPath(dataDir),
			"mcp tokens",
			func() map[string]storedToken { return map[string]storedToken{} },
			func(m *map[string]storedToken) {
				if *m == nil {
					*m = map[string]storedToken{}
				}
			},
			cloneTokenMap,
		),
	}
}

// Path 返回 token 哈希账本路径
func (s *TokenStore) Path() string {
	return s.file.Path()
}

func cloneTokenMap(src map[string]storedToken) map[string]storedToken {
	dst := make(map[string]storedToken, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func purgeExpiredTokens(tokens map[string]storedToken, now time.Time) bool {
	changed := false
	for h, tok := range tokens {
		if !tok.ExpiresAt.After(now) {
			delete(tokens, h)
			changed = true
		}
	}
	return changed
}

type tokenPair struct {
	accessToken  string
	refreshToken string
	accessHash   string
	refreshHash  string
	accessEntry  storedToken
	refreshEntry storedToken
}

func newTokenPair(clientID, scope, resource string, now time.Time) (tokenPair, error) {
	accessRaw, err := randomHex(32)
	if err != nil {
		return tokenPair{}, err
	}
	refreshRaw, err := randomHex(32)
	if err != nil {
		return tokenPair{}, err
	}
	accessToken := "cwa_" + accessRaw
	refreshToken := "cwr_" + refreshRaw
	accessHash := HashSecret(accessToken)
	refreshHash := HashSecret(refreshToken)
	return tokenPair{
		accessToken:  accessToken,
		refreshToken: refreshToken,
		accessHash:   accessHash,
		refreshHash:  refreshHash,
		accessEntry: storedToken{
			ClientID:  clientID,
			Kind:      tokenKindAccess,
			Scope:     scope,
			Resource:  resource,
			PairHash:  refreshHash,
			ExpiresAt: now.Add(accessTokenTTL),
		},
		refreshEntry: storedToken{
			ClientID:  clientID,
			Kind:      tokenKindRefresh,
			Scope:     scope,
			Resource:  resource,
			PairHash:  accessHash,
			ExpiresAt: now.Add(refreshTokenTTL),
		},
	}, nil
}

// IssuePair 签发一组新的 access_token + refresh_token（落盘仅存哈希）
func (s *TokenStore) IssuePair(clientID, scope, resource string, now time.Time) (accessToken, refreshToken string, expiresIn int, err error) {
	pair, err := newTokenPair(clientID, scope, resource, now)
	if err != nil {
		return "", "", 0, err
	}
	err = s.file.mutate(func(tokens *map[string]storedToken) (bool, error) {
		purgeExpiredTokens(*tokens, now)
		(*tokens)[pair.accessHash] = pair.accessEntry
		(*tokens)[pair.refreshHash] = pair.refreshEntry
		return true, nil
	}, nil)
	if err != nil {
		return "", "", 0, err
	}
	return pair.accessToken, pair.refreshToken, int(accessTokenTTL.Seconds()), nil
}

// LookupAccessToken 查询并校验 access_token（热路径无锁读取；仅在命中过期条目时加锁惰性清理）
func (s *TokenStore) LookupAccessToken(token string, now time.Time) (storedToken, bool, error) {
	if token == "" {
		return storedToken{}, false, nil
	}
	tokens, err := s.file.Read()
	if err != nil {
		return storedToken{}, false, err
	}
	h := HashSecret(token)
	tok, ok := tokens[h]
	if !ok || tok.Kind != tokenKindAccess {
		return storedToken{}, false, nil
	}
	if !tok.ExpiresAt.After(now) {
		_ = s.file.mutate(func(m *map[string]storedToken) (bool, error) {
			if cur, exists := (*m)[h]; exists && !cur.ExpiresAt.After(now) {
				delete(*m, h)
				return true, nil
			}
			return false, nil
		}, nil)
		return storedToken{}, false, nil
	}
	return tok, true, nil
}

// RotatePair 在单次文件锁事务内原子消费旧 refresh_token（及其配对 access_token）并签发新 token 对
func (s *TokenStore) RotatePair(clientID, refreshToken string, now time.Time) (accessToken, newRefreshToken string, expiresIn int, scope string, ok bool, err error) {
	if refreshToken == "" {
		return "", "", 0, "", false, nil
	}
	// 先生成随机串与哈希，避免在持锁区内做 CSPRNG I/O
	pair, err := newTokenPair(clientID, "", "", now)
	if err != nil {
		return "", "", 0, "", false, err
	}
	oldHash := HashSecret(refreshToken)

	err = s.file.mutate(func(tokens *map[string]storedToken) (bool, error) {
		tok, exists := (*tokens)[oldHash]
		if !exists || tok.Kind != tokenKindRefresh || tok.ClientID != clientID {
			return false, nil
		}
		// 无论是否过期均先消费旧 refresh_token 与其配对 access_token
		delete(*tokens, oldHash)
		if tok.PairHash != "" {
			delete(*tokens, tok.PairHash)
		}
		purgeExpiredTokens(*tokens, now)
		if !tok.ExpiresAt.After(now) {
			return true, nil
		}
		scope = tok.Scope
		pair.accessEntry.Scope = tok.Scope
		pair.accessEntry.Resource = tok.Resource
		pair.refreshEntry.Scope = tok.Scope
		pair.refreshEntry.Resource = tok.Resource
		(*tokens)[pair.accessHash] = pair.accessEntry
		(*tokens)[pair.refreshHash] = pair.refreshEntry
		ok = true
		return true, nil
	}, nil)
	if err != nil || !ok {
		return "", "", 0, "", false, err
	}
	return pair.accessToken, pair.refreshToken, int(accessTokenTTL.Seconds()), scope, true, nil
}

// RevokeToken 吊销属于指定 clientID 的某个 token 及其配对 token，并顺带清理过期条目
func (s *TokenStore) RevokeToken(clientID, token string, now time.Time) error {
	if token == "" {
		return nil
	}
	h := HashSecret(token)
	return s.file.mutate(func(tokens *map[string]storedToken) (bool, error) {
		changed := purgeExpiredTokens(*tokens, now)
		tok, ok := (*tokens)[h]
		if !ok || tok.ClientID != clientID {
			return changed, nil
		}
		delete(*tokens, h)
		if tok.PairHash != "" {
			delete(*tokens, tok.PairHash)
		}
		return true, nil
	}, nil)
}

// RevokeClientTokens 删除指定 clientID 关联的全部 token（用于 client remove 级联吊销）
func (s *TokenStore) RevokeClientTokens(clientID string) error {
	return s.file.mutate(func(tokens *map[string]storedToken) (bool, error) {
		changed := false
		for h, tok := range *tokens {
			if tok.ClientID == clientID {
				delete(*tokens, h)
				changed = true
			}
		}
		return changed, nil
	}, nil)
}

type rateWindow struct {
	count   int
	resetAt time.Time
}

// OAuthServer 实现极简 OAuth 2.1 授权服务（授权码 + PKCE S256 + 强制客户端密钥 + Refresh 轮换 + 分区限流）
type OAuthServer struct {
	configStore *ConfigStore
	tokenStore  *TokenStore
	nowFunc     func() time.Time

	codeMu sync.Mutex
	codes  map[string]authCodeEntry

	rateMu  sync.Mutex
	buckets map[string]rateWindow
}

// NewOAuthServer 构造 OAuth 2.1 服务实例
func NewOAuthServer(configStore *ConfigStore, tokenStore *TokenStore) *OAuthServer {
	return &OAuthServer{
		configStore: configStore,
		tokenStore:  tokenStore,
		nowFunc:     time.Now,
		codes:       map[string]authCodeEntry{},
		buckets:     map[string]rateWindow{},
	}
}

func clientIP(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err == nil && host != "" {
		return host
	}
	return remoteAddr
}

func (o *OAuthServer) allowRate(key string, now time.Time) bool {
	o.rateMu.Lock()
	defer o.rateMu.Unlock()
	if len(o.buckets) > 1024 {
		for k, b := range o.buckets {
			if !b.resetAt.After(now) {
				delete(o.buckets, k)
			}
		}
	}
	b, ok := o.buckets[key]
	if !ok || !b.resetAt.After(now) {
		o.buckets[key] = rateWindow{count: 1, resetAt: now.Add(rateLimitWindow)}
		return true
	}
	if b.count >= maxAuthRequestsPerWindow {
		return false
	}
	b.count++
	o.buckets[key] = b
	return true
}

func (o *OAuthServer) now() time.Time {
	if o.nowFunc != nil {
		return o.nowFunc()
	}
	return time.Now()
}

// RegisterRoutes 在 mux 上注册 OAuth 2.1 发现、授权、令牌与吊销路由
func (o *OAuthServer) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc(prmMetadataPath, o.handleProtectedResourceMetadata)
	mux.HandleFunc(prmMCPMetadataPath, o.handleProtectedResourceMetadata)
	mux.HandleFunc(oauthMetadataPath, o.handleAuthServerMetadata)
	mux.HandleFunc(authorizePath, o.handleAuthorize)
	mux.HandleFunc(tokenPath, o.handleToken)
	mux.HandleFunc(revokePath, o.handleRevoke)
}

// RequireAuth 返回适配官方 MCP SDK 的 Bearer Token 鉴权中间件（按 public_url 缓存，热变更时自动重建）
func (o *OAuthServer) RequireAuth() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		var (
			mu            sync.Mutex
			cachedURL     string
			cachedHandler http.Handler
		)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			publicURL, ok := o.requirePublicURL(w)
			if !ok {
				return
			}
			mu.Lock()
			if cachedHandler == nil || cachedURL != publicURL {
				cachedURL = publicURL
				cachedHandler = auth.RequireBearerToken(o.verifyBearerToken, &auth.RequireBearerTokenOptions{
					ResourceMetadataURL: publicURL + prmMetadataPath,
				})(next)
			}
			h := cachedHandler
			mu.Unlock()
			h.ServeHTTP(w, r)
		})
	}
}

func (o *OAuthServer) verifyBearerToken(ctx context.Context, token string, req *http.Request) (*auth.TokenInfo, error) {
	tok, ok, err := o.tokenStore.LookupAccessToken(token, o.now())
	if err != nil || !ok {
		return nil, auth.ErrInvalidToken
	}
	// 实时热校验 client 是否仍存在于 mcp.json；
	// 仅在确定 client 已被移除（err == nil && !exists）时才级联清理 token，避免瞬时读/解析错误误删全部活跃凭证。
	exists, err := o.configStore.HasClient(tok.ClientID)
	if err != nil {
		return nil, auth.ErrInvalidToken
	}
	if !exists {
		_ = o.tokenStore.RevokeClientTokens(tok.ClientID)
		return nil, auth.ErrInvalidToken
	}
	var scopes []string
	if tok.Scope != "" {
		scopes = strings.Fields(tok.Scope)
	}
	return &auth.TokenInfo{
		UserID:     tok.ClientID,
		Scopes:     scopes,
		Expiration: tok.ExpiresAt,
	}, nil
}

func (o *OAuthServer) requirePublicURL(w http.ResponseWriter) (string, bool) {
	cfg, err := o.configStore.Load()
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "invalid mcp public_url configuration")
		return "", false
	}
	publicURL, err := ValidatePublicURL(cfg.PublicURL)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "invalid mcp public_url configuration")
		return "", false
	}
	return publicURL, true
}

func (o *OAuthServer) handleProtectedResourceMetadata(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodOptions {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	publicURL, ok := o.requirePublicURL(w)
	if !ok {
		return
	}
	meta := &oauthex.ProtectedResourceMetadata{
		Resource:               publicURL + "/mcp",
		AuthorizationServers:   []string{publicURL},
		ScopesSupported:        []string{defaultOAuthScope},
		BearerMethodsSupported: []string{"header"},
		ResourceName:           "cworker MCP Server",
	}
	auth.ProtectedResourceMetadataHandler(meta).ServeHTTP(w, r)
}

func (o *OAuthServer) handleAuthServerMetadata(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	publicURL, ok := o.requirePublicURL(w)
	if !ok {
		return
	}
	meta := oauthex.AuthServerMeta{
		Issuer:                                     publicURL,
		AuthorizationEndpoint:                      publicURL + authorizePath,
		TokenEndpoint:                              publicURL + tokenPath,
		RevocationEndpoint:                         publicURL + revokePath,
		ResponseTypesSupported:                     []string{"code"},
		GrantTypesSupported:                        []string{"authorization_code", "refresh_token"},
		TokenEndpointAuthMethodsSupported:          []string{"client_secret_post", "client_secret_basic"},
		CodeChallengeMethodsSupported:              []string{"S256"},
		ScopesSupported:                            []string{defaultOAuthScope},
		AuthorizationResponseIssParameterSupported: true,
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(meta)
}

func (o *OAuthServer) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	setNoStoreHeaders(w)
	if r.Method != http.MethodGet {
		writeOAuthError(w, http.StatusMethodNotAllowed, "invalid_request", "GET required")
		return
	}
	now := o.now()
	if !o.allowRate("authorize:"+clientIP(r.RemoteAddr), now) {
		writeOAuthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "rate limit exceeded")
		return
	}
	publicURL, ok := o.requirePublicURL(w)
	if !ok {
		return
	}

	q := r.URL.Query()
	responseType := q.Get("response_type")
	clientID := strings.TrimSpace(q.Get("client_id"))
	redirectURI := strings.TrimSpace(q.Get("redirect_uri"))
	state := q.Get("state")
	codeChallenge := strings.TrimSpace(q.Get("code_challenge"))
	codeChallengeMethod := strings.TrimSpace(q.Get("code_challenge_method"))
	scope := strings.TrimSpace(q.Get("scope"))
	if scope == "" {
		scope = defaultOAuthScope
	}
	resource := strings.TrimSpace(q.Get("resource"))

	if clientID == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "missing client_id")
		return
	}
	clientRec, exists, err := o.configStore.GetClient(clientID)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to load client config")
		return
	}
	if !exists {
		writeOAuthError(w, http.StatusBadRequest, "unauthorized_client", "unknown client_id")
		return
	}

	parsedRedirect, err := parseAllowedURL(redirectURI, "redirect_uri", false)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	// 若该客户端登记了 redirect_uris 白名单，严格要求完全精确匹配（防 Open Redirect）
	if len(clientRec.RedirectURIs) > 0 && !containsExact(clientRec.RedirectURIs, redirectURI) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "redirect_uri is not registered for this client")
		return
	}

	// 以下错误按 RFC 6749 可安全回传给已校验的 redirect_uri
	if responseType != "code" {
		redirectOAuthError(w, r, parsedRedirect, "unsupported_response_type", "only response_type=code is supported", state, publicURL)
		return
	}
	if resource != "" && strings.TrimRight(resource, "/") != publicURL+"/mcp" {
		redirectOAuthError(w, r, parsedRedirect, "invalid_target", "resource must match "+publicURL+"/mcp", state, publicURL)
		return
	}
	for _, s := range strings.Fields(scope) {
		if s != defaultOAuthScope {
			redirectOAuthError(w, r, parsedRedirect, "invalid_scope", "unsupported scope: "+s, state, publicURL)
			return
		}
	}
	if codeChallenge == "" || codeChallengeMethod != "S256" {
		redirectOAuthError(w, r, parsedRedirect, "invalid_request", "PKCE with code_challenge_method=S256 is required", state, publicURL)
		return
	}

	code, err := randomHex(24)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to generate authorization code")
		return
	}

	o.codeMu.Lock()
	clientPending := 0
	for k, v := range o.codes {
		if !v.expiresAt.After(now) {
			delete(o.codes, k)
			continue
		}
		if v.clientID == clientID {
			clientPending++
		}
	}
	if clientPending >= maxPendingCodesPerClient || len(o.codes) >= maxPendingCodes {
		o.codeMu.Unlock()
		writeOAuthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "too many pending authorization requests")
		return
	}
	o.codes[code] = authCodeEntry{
		clientID:      clientID,
		redirectURI:   redirectURI,
		codeChallenge: codeChallenge,
		resource:      resource,
		scope:         defaultOAuthScope,
		expiresAt:     now.Add(authCodeTTL),
	}
	o.codeMu.Unlock()

	rq := parsedRedirect.Query()
	rq.Set("code", code)
	if state != "" {
		rq.Set("state", state)
	}
	rq.Set("iss", publicURL)
	parsedRedirect.RawQuery = rq.Encode()
	http.Redirect(w, r, parsedRedirect.String(), http.StatusFound)
}

func (o *OAuthServer) authenticateClientPost(w http.ResponseWriter, r *http.Request, setBasicChallenge bool) (string, bool) {
	setNoStoreHeaders(w)
	if r.Method != http.MethodPost {
		writeOAuthError(w, http.StatusMethodNotAllowed, "invalid_request", "POST required")
		return "", false
	}
	if !o.allowRate("post:"+r.URL.Path+":"+clientIP(r.RemoteAddr), o.now()) {
		writeOAuthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "rate limit exceeded")
		return "", false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxOAuthFormBytes)
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "invalid form body")
		return "", false
	}
	clientID, clientSecret, err := extractClientCredentials(r)
	if err != nil {
		writeOAuthError(w, http.StatusUnauthorized, "invalid_client", err.Error())
		return "", false
	}
	ok, err := o.configStore.VerifyClientSecret(clientID, clientSecret)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to verify client")
		return "", false
	}
	if !ok {
		if setBasicChallenge {
			w.Header().Set("WWW-Authenticate", `Basic realm="cworker-mcp"`)
		}
		writeOAuthError(w, http.StatusUnauthorized, "invalid_client", "invalid client credentials")
		return "", false
	}
	return clientID, true
}

func (o *OAuthServer) handleToken(w http.ResponseWriter, r *http.Request) {
	clientID, ok := o.authenticateClientPost(w, r, true)
	if !ok {
		return
	}

	grantType := r.PostForm.Get("grant_type")
	switch grantType {
	case "authorization_code":
		o.handleAuthorizationCodeGrant(w, r, clientID)
	case "refresh_token":
		o.handleRefreshTokenGrant(w, r, clientID)
	default:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "supported grant_types: authorization_code, refresh_token")
	}
}

func (o *OAuthServer) handleAuthorizationCodeGrant(w http.ResponseWriter, r *http.Request, clientID string) {
	code := strings.TrimSpace(r.PostForm.Get("code"))
	redirectURI := strings.TrimSpace(r.PostForm.Get("redirect_uri"))
	codeVerifier := strings.TrimSpace(r.PostForm.Get("code_verifier"))

	if code == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "missing authorization code")
		return
	}

	now := o.now()
	o.codeMu.Lock()
	entry, found := o.codes[code]
	if found {
		// 单次消费：无论后续校验是否成功都立即销毁，彻底防重放
		delete(o.codes, code)
	}
	o.codeMu.Unlock()

	if !found || !entry.expiresAt.After(now) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "authorization code is invalid or expired")
		return
	}
	if entry.clientID != clientID {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "client_id mismatch")
		return
	}
	if entry.redirectURI != redirectURI {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "redirect_uri mismatch")
		return
	}
	if !verifyPKCES256(codeVerifier, entry.codeChallenge) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "invalid PKCE code_verifier")
		return
	}

	accessToken, refreshToken, expiresIn, err := o.tokenStore.IssuePair(clientID, entry.scope, entry.resource, now)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to issue tokens")
		return
	}
	writeTokenResponse(w, accessToken, refreshToken, expiresIn, entry.scope)
}

func (o *OAuthServer) handleRefreshTokenGrant(w http.ResponseWriter, r *http.Request, clientID string) {
	refreshToken := strings.TrimSpace(r.PostForm.Get("refresh_token"))
	if refreshToken == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "missing refresh_token")
		return
	}
	accessToken, newRefreshToken, expiresIn, scope, ok, err := o.tokenStore.RotatePair(clientID, refreshToken, o.now())
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to rotate tokens")
		return
	}
	if !ok {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh_token is invalid or expired")
		return
	}
	writeTokenResponse(w, accessToken, newRefreshToken, expiresIn, scope)
}

func (o *OAuthServer) handleRevoke(w http.ResponseWriter, r *http.Request) {
	clientID, ok := o.authenticateClientPost(w, r, false)
	if !ok {
		return
	}
	_ = o.tokenStore.RevokeToken(clientID, strings.TrimSpace(r.PostForm.Get("token")), o.now())
	// RFC 7009：吊销端点对不存在或已失效的 token 仍返回 200 OK
	w.WriteHeader(http.StatusOK)
}

func extractClientCredentials(r *http.Request) (string, string, error) {
	basicID, basicSecret, hasBasic := r.BasicAuth()
	formID := r.PostForm.Get("client_id")
	formSecret := r.PostForm.Get("client_secret")
	hasForm := r.PostForm.Has("client_id") || r.PostForm.Has("client_secret")

	if hasBasic && hasForm {
		return "", "", errors.New("multiple client authentication methods provided")
	}
	if hasBasic {
		// RFC 6749 §2.3.1: HTTP Basic 凭证需先做 URL 解码
		decodedID, err := url.QueryUnescape(basicID)
		if err != nil {
			return "", "", errors.New("invalid basic auth client_id encoding")
		}
		decodedSecret, err := url.QueryUnescape(basicSecret)
		if err != nil {
			return "", "", errors.New("invalid basic auth client_secret encoding")
		}
		if decodedID == "" || decodedSecret == "" {
			return "", "", errors.New("missing client credentials")
		}
		return decodedID, decodedSecret, nil
	}
	if formID == "" || formSecret == "" {
		return "", "", errors.New("missing client_id or client_secret")
	}
	return formID, formSecret, nil
}

func containsExact(list []string, target string) bool {
	for _, v := range list {
		if v == target {
			return true
		}
	}
	return false
}

func verifyPKCES256(verifier, challenge string) bool {
	// RFC 7636 §4.1: code_verifier 长度须为 43..128 个 unreserved 字符 [A-Za-z0-9\-._~]
	if len(verifier) < 43 || len(verifier) > 128 || challenge == "" {
		return false
	}
	for i := 0; i < len(verifier); i++ {
		c := verifier[i]
		isUnreserved := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '.' || c == '_' || c == '~'
		if !isUnreserved {
			return false
		}
	}
	sum := sha256.Sum256([]byte(verifier))
	computed := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(computed), []byte(challenge)) == 1
}

func writeTokenResponse(w http.ResponseWriter, accessToken, refreshToken string, expiresIn int, scope string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"access_token":  accessToken,
		"token_type":    tokenTypeBearer,
		"expires_in":    expiresIn,
		"refresh_token": refreshToken,
		"scope":         scope,
	})
}

func writeOAuthError(w http.ResponseWriter, status int, code, desc string) {
	setNoStoreHeaders(w)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"error":             code,
		"error_description": desc,
	})
}

func redirectOAuthError(w http.ResponseWriter, r *http.Request, target *url.URL, code, desc, state, issuer string) {
	q := target.Query()
	q.Set("error", code)
	if desc != "" {
		q.Set("error_description", desc)
	}
	if state != "" {
		q.Set("state", state)
	}
	if issuer != "" {
		q.Set("iss", issuer)
	}
	target.RawQuery = q.Encode()
	http.Redirect(w, r, target.String(), http.StatusFound)
}

func setNoStoreHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
}
