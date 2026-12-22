package mcp

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"cworker/pkg/protocol"
)

const (
	// DefaultBindAddr 默认仅绑定回环地址，防止未配置反代与防火墙时直接暴露明文 HTTP；
	// 当 Caddy 运行在 Docker 容器内时，请显式传入 --bind 0.0.0.0:19002（或 Docker 网桥 IP）并配合防火墙限制公网直连。
	DefaultBindAddr = "127.0.0.1:" + protocol.DefaultMCPPortStr

	secretHashPrefix = "sha256:"
)

var (
	ErrClientNotFound = errors.New("mcp client not found")
	ErrClientExists   = errors.New("mcp client label already exists")
	ErrInvalidConfig  = errors.New("invalid mcp config")
)

// ClientRecord 单个 OAuth 客户端账本条目（仅持久化密钥哈希，绝不落盘明文）
type ClientRecord struct {
	Label            string    `json:"label"`
	SecretHash       string    `json:"secret_hash"`
	RedirectURIs     []string  `json:"redirect_uris,omitempty"`      // 精确匹配白名单（防 Open Redirect）
	AllowAnyRedirect bool      `json:"allow_any_redirect,omitempty"` // 显式放开任意 https:// 或回环 http:// 回调（仅首次调试使用）
	CreatedAt        time.Time `json:"created_at"`
}

// Config ~/.cworker/mcp.json 权威结构
type Config struct {
	Enabled        bool                    `json:"enabled"`
	Bind           string                  `json:"bind"`
	PublicURL      string                  `json:"public_url"`
	TrustedProxies []string                `json:"trusted_proxies,omitempty"` // 允许读取 X-Forwarded-For / X-Real-IP 的反代 IP/CIDR 白名单
	Clients        map[string]ClientRecord `json:"clients"`
}

// ClientView 对外展示的客户端脱敏视图（绝不包含 SecretHash）
type ClientView struct {
	ClientID         string    `json:"client_id"`
	Label            string    `json:"label"`
	RedirectURIs     []string  `json:"redirect_uris,omitempty"`
	AllowAnyRedirect bool      `json:"allow_any_redirect,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
}

// GeneratedClient 新增客户端时一次性返回的明文凭证
type GeneratedClient struct {
	ClientID     string
	ClientSecret string
	Label        string
	CreatedAt    time.Time
}

// ConfigStore 管理 mcp.json 的原子落盘与基于 SHA-256 内容摘要的免重启热加载
type ConfigStore struct {
	file *jsonFileStore[Config]
}

// DefaultConfigPath 返回指定 dataDir 下的 mcp.json 路径
func DefaultConfigPath(dataDir string) string {
	return filepath.Join(dataDir, protocol.MCPConfigFileName)
}

// NewConfigStore 创建配置账本管理器
func NewConfigStore(dataDir string) *ConfigStore {
	return &ConfigStore{
		file: newJSONFileStore(
			DefaultConfigPath(dataDir),
			"mcp config",
			func() Config {
				return Config{Bind: DefaultBindAddr, Clients: map[string]ClientRecord{}}
			},
			func(c *Config) {
				if c.Bind == "" {
					c.Bind = DefaultBindAddr
				}
				if c.Clients == nil {
					c.Clients = map[string]ClientRecord{}
				}
			},
			cloneConfig,
		),
	}
}

// Path 返回配置文件绝对路径
func (s *ConfigStore) Path() string {
	return s.file.Path()
}

// parseAllowedURL 统一校验公网 URL（public_url 与 OAuth redirect_uri 共用）：
// 仅允许 https:// 或回环地址 http://，拒绝空 hostname、userinfo 与 fragment；originOnly 时同时拒绝 query 与 path。
func parseAllowedURL(raw, field string, originOnly bool) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: %s is required", ErrInvalidConfig, field)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid %s %q: %v", ErrInvalidConfig, field, raw, err)
	}
	if u.Host == "" || u.Hostname() == "" {
		return nil, fmt.Errorf("%w: %s missing host: %q", ErrInvalidConfig, field, raw)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: %s must not contain userinfo", ErrInvalidConfig, field)
	}
	if u.Fragment != "" {
		return nil, fmt.Errorf("%w: %s must not contain fragment", ErrInvalidConfig, field)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	switch u.Scheme {
	case "https":
	case "http":
		if !isLoopbackHost(u.Hostname()) {
			return nil, fmt.Errorf("%w: %s must use https:// (http:// is only allowed for loopback)", ErrInvalidConfig, field)
		}
	default:
		return nil, fmt.Errorf("%w: unsupported %s scheme %q", ErrInvalidConfig, field, u.Scheme)
	}
	if originOnly {
		if u.RawQuery != "" {
			return nil, fmt.Errorf("%w: %s must not contain query", ErrInvalidConfig, field)
		}
		u.Host = strings.ToLower(u.Host)
		u.Path = strings.TrimRight(u.Path, "/")
		if u.Path != "" {
			return nil, fmt.Errorf("%w: %s must be origin only (no path suffix like /mcp)", ErrInvalidConfig, field)
		}
	}
	return u, nil
}

// ValidatePublicURL 校验并归一化 public_url（仅允许 https://，或回环地址 http:// 供本地联调）
func ValidatePublicURL(raw string) (string, error) {
	u, err := parseAllowedURL(raw, "public_url", true)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(u.String(), "/"), nil
}

// ValidateBindAddr 校验监听地址格式 (host:port)
func ValidateBindAddr(bind string) (string, error) {
	trimmed := strings.TrimSpace(bind)
	if trimmed == "" {
		return DefaultBindAddr, nil
	}
	_, _, err := net.SplitHostPort(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: invalid bind address %q (expected host:port): %v", ErrInvalidConfig, bind, err)
	}
	return trimmed, nil
}

// HashSecret 计算 SHA-256 哈希字符串
func HashSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return secretHashPrefix + hex.EncodeToString(sum[:])
}

// VerifySecretHash 常量时间校验明文密钥与持久化哈希是否匹配
func VerifySecretHash(secret, storedHash string) bool {
	if secret == "" || !strings.HasPrefix(storedHash, secretHashPrefix) {
		return false
	}
	expected := HashSecret(secret)
	return subtle.ConstantTimeCompare([]byte(expected), []byte(storedHash)) == 1
}

// Load 读取最新配置；文件不存在时返回空 Config（Enabled=false）且不报错
func (s *ConfigStore) Load() (Config, error) {
	return s.file.Read()
}

// Enable 开启 MCP 并写入监听地址与公网域名（保留现有 clients）
func (s *ConfigStore) Enable(publicURL, bind string) (Config, error) {
	normURL, err := ValidatePublicURL(publicURL)
	if err != nil {
		return Config{}, err
	}
	normBind, err := ValidateBindAddr(bind)
	if err != nil {
		return Config{}, err
	}
	return s.file.Update(func(cfg *Config) (bool, error) {
		cfg.Enabled = true
		cfg.PublicURL = normURL
		cfg.Bind = normBind
		return true, nil
	})
}

// Disable 关闭 MCP 开关（保留 clients 与配置以便后续恢复）
func (s *ConfigStore) Disable() (Config, error) {
	return s.file.Update(func(cfg *Config) (bool, error) {
		cfg.Enabled = false
		return true, nil
	})
}

// AddClientOptions 新增 OAuth 客户端选项
type AddClientOptions struct {
	RedirectURIs     []string
	AllowAnyRedirect bool
}

// AddClient 创建新的 OAuth 客户端；默认强制要求至少一个精确匹配的 redirect_uri，除非显式设置 AllowAnyRedirect。
func (s *ConfigStore) AddClient(label string, opts AddClientOptions) (*GeneratedClient, error) {
	label = strings.TrimSpace(label)
	if label == "" {
		return nil, fmt.Errorf("%w: client label cannot be empty", ErrInvalidConfig)
	}
	normRedirects := make([]string, 0, len(opts.RedirectURIs))
	seen := make(map[string]struct{}, len(opts.RedirectURIs))
	for _, ruri := range opts.RedirectURIs {
		trimmed := strings.TrimSpace(ruri)
		if trimmed == "" {
			continue
		}
		if _, err := parseAllowedURL(trimmed, "redirect_uri", false); err != nil {
			return nil, err
		}
		if _, dup := seen[trimmed]; !dup {
			seen[trimmed] = struct{}{}
			normRedirects = append(normRedirects, trimmed)
		}
	}
	if len(normRedirects) == 0 && !opts.AllowAnyRedirect {
		return nil, fmt.Errorf("%w: at least one --redirect-uri is required (or pass --allow-any-redirect-uri explicitly)", ErrInvalidConfig)
	}
	var gen *GeneratedClient
	err := s.file.mutate(func(cfg *Config) (bool, error) {
		for id, rec := range cfg.Clients {
			if strings.EqualFold(rec.Label, label) || strings.EqualFold(id, label) {
				return false, fmt.Errorf("%w: %q", ErrClientExists, label)
			}
		}
		idHex, err := randomHex(12)
		if err != nil {
			return false, err
		}
		secretHex, err := randomHex(32)
		if err != nil {
			return false, err
		}
		clientID := "cw_" + idHex
		now := time.Now().UTC()
		cfg.Clients[clientID] = ClientRecord{
			Label:            label,
			SecretHash:       HashSecret(secretHex),
			RedirectURIs:     normRedirects,
			AllowAnyRedirect: opts.AllowAnyRedirect && len(normRedirects) == 0,
			CreatedAt:        now,
		}
		gen = &GeneratedClient{
			ClientID:     clientID,
			ClientSecret: secretHex,
			Label:        label,
			CreatedAt:    now,
		}
		return true, nil
	}, nil)
	if err != nil {
		return nil, err
	}
	return gen, nil
}

// RemoveClient 按 client_id 或 label 移除客户端，返回被移除的 client_id 与 label
func (s *ConfigStore) RemoveClient(labelOrID string) (string, string, error) {
	target := strings.TrimSpace(labelOrID)
	if target == "" {
		return "", "", fmt.Errorf("%w: client label or id cannot be empty", ErrInvalidConfig)
	}
	var removedID, removedLabel string
	err := s.file.mutate(func(cfg *Config) (bool, error) {
		// 精确匹配 client_id 优先，其次按 label 忽略大小写匹配
		if rec, ok := cfg.Clients[target]; ok {
			delete(cfg.Clients, target)
			removedID, removedLabel = target, rec.Label
			return true, nil
		}
		for id, rec := range cfg.Clients {
			if strings.EqualFold(rec.Label, target) {
				delete(cfg.Clients, id)
				removedID, removedLabel = id, rec.Label
				return true, nil
			}
		}
		return false, fmt.Errorf("%w: %q", ErrClientNotFound, target)
	}, nil)
	if err != nil {
		return "", "", err
	}
	return removedID, removedLabel, nil
}

// ListClients 返回所有已登记客户端的脱敏视图（按创建时间升序）
func (s *ConfigStore) ListClients() ([]ClientView, error) {
	cfg, err := s.Load()
	if err != nil {
		return nil, err
	}
	views := make([]ClientView, 0, len(cfg.Clients))
	for id, rec := range cfg.Clients {
		views = append(views, ClientView{
			ClientID:         id,
			Label:            rec.Label,
			RedirectURIs:     append([]string(nil), rec.RedirectURIs...),
			AllowAnyRedirect: rec.AllowAnyRedirect,
			CreatedAt:        rec.CreatedAt,
		})
	}
	sort.Slice(views, func(i, j int) bool {
		if views[i].CreatedAt.Equal(views[j].CreatedAt) {
			return views[i].ClientID < views[j].ClientID
		}
		return views[i].CreatedAt.Before(views[j].CreatedAt)
	})
	return views, nil
}

// GetClient 热加载获取指定 client_id 的记录
func (s *ConfigStore) GetClient(clientID string) (ClientRecord, bool, error) {
	cfg, err := s.Load()
	if err != nil {
		return ClientRecord{}, false, err
	}
	rec, ok := cfg.Clients[clientID]
	return rec, ok, nil
}

// HasClient 热加载检查 client_id 是否仍处于有效状态
func (s *ConfigStore) HasClient(clientID string) (bool, error) {
	_, ok, err := s.GetClient(clientID)
	return ok, err
}

// VerifyClientSecret 热加载并常量时间校验 client_id 与 client_secret
func (s *ConfigStore) VerifyClientSecret(clientID, secret string) (bool, error) {
	rec, ok, err := s.GetClient(clientID)
	if err != nil || !ok {
		return false, err
	}
	return VerifySecretHash(secret, rec.SecretHash), nil
}

func cloneConfig(src Config) Config {
	dst := Config{
		Enabled:        src.Enabled,
		Bind:           src.Bind,
		PublicURL:      src.PublicURL,
		TrustedProxies: append([]string(nil), src.TrustedProxies...),
		Clients:        make(map[string]ClientRecord, len(src.Clients)),
	}
	for k, v := range src.Clients {
		cp := v
		if len(v.RedirectURIs) > 0 {
			cp.RedirectURIs = append([]string(nil), v.RedirectURIs...)
		}
		dst.Clients[k] = cp
	}
	return dst
}

func randomHex(numBytes int) (string, error) {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate random bytes failed: %w", err)
	}
	return hex.EncodeToString(b), nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ParseTrustedProxies 解析并校验可信代理 IP/CIDR 列表（仅合法条目生效）
func ParseTrustedProxies(raw []string) []*net.IPNet {
	if len(raw) == 0 {
		return nil
	}
	nets := make([]*net.IPNet, 0, len(raw))
	for _, item := range raw {
		s := strings.TrimSpace(item)
		if s == "" {
			continue
		}
		if _, cidr, err := net.ParseCIDR(s); err == nil {
			nets = append(nets, cidr)
			continue
		}
		ip := net.ParseIP(s)
		if ip == nil {
			continue
		}
		bits := 128
		if v4 := ip.To4(); v4 != nil {
			ip = v4
			bits = 32
		}
		nets = append(nets, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
	}
	return nets
}
