package main

import (
	"context"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"
)

// WebHandler handles web UI
type WebHandler struct {
	oauthConfig *OAuthConfig
	tokenStore  *TokenStore
	domain      string
	secret      string // For session validation
	pagesDir    string
	metadataKey []byte
	scanner     *PagesScanner
}

// The control host is restricted by the operator. A saved backend grant lets
// its status pages work after the browser session has expired.
func (h *WebHandler) storedControlUser() string {
	if h.tokenStore == nil {
		return ""
	}
	users := h.tokenStore.List()
	sort.Strings(users)
	for _, user := range users {
		if token := h.tokenStore.Get(user); token != nil && token.AccessToken != "" && (token.ExpiresAt.IsZero() || token.ExpiresAt.After(time.Now())) {
			return user
		}
	}
	return ""
}

// NewWebHandler creates a new web handler
func NewWebHandler(oauthConfig *OAuthConfig, tokenStore *TokenStore, domain, secret string) *WebHandler {
	return &WebHandler{
		oauthConfig: oauthConfig,
		tokenStore:  tokenStore,
		domain:      domain,
		secret:      secret,
	}
}

// maskUsername masks username for privacy (shows first char only)
func maskUsername(username string) string {
	if len(username) <= 1 {
		return username[:1] + "***"
	}
	return username[:1] + strings.Repeat("*", len(username)-1)
}

// HandleIndex renders the home page
func (h *WebHandler) HandleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		// Let other handlers deal with non-root paths
		return
	}

	hasOAuth := h.oauthConfig != nil && h.oauthConfig.ClientID != ""
	hasGrant := h.tokenStore != nil && len(h.tokenStore.List()) > 0

	data := struct {
		Domain   string
		HasOAuth bool
		HasGrant bool
	}{
		Domain:   h.domain,
		HasOAuth: hasOAuth,
		HasGrant: hasGrant,
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	tmpl := template.Must(template.New("index").Parse(indexTemplate))
	_ = tmpl.Execute(w, data)
}

// HandleStatus shows the saved backend authorization on the operator-gated host.
func (h *WebHandler) HandleStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	// Validate session to get authenticated username
	sessionCookie, err := r.Cookie(sessionCookieName)
	authUsername := ""
	if err == nil && sessionCookie != nil {
		authUsername = ValidateSession(sessionCookie, h.secret)
	}
	if authUsername != "" && h.tokenStore != nil {
		token := h.tokenStore.Get(authUsername)
		if token == nil || token.AccessToken == "" || (!token.ExpiresAt.IsZero() && !token.ExpiresAt.After(time.Now())) {
			authUsername = ""
		}
	}

	if authUsername == "" {
		authUsername = h.storedControlUser()
	}
	// If no grant exists yet, show the one-time authorization prompt.
	if authUsername == "" {
		h.showStatusLoginPrompt(w, r)
		return
	}

	// Show status for the saved backend authorization on an operator-gated host.
	h.showUserStatus(r.Context(), w, authUsername)
}

// showStatusLoginPrompt shows a page prompting user to authorize
func (h *WebHandler) showStatusLoginPrompt(w http.ResponseWriter, r *http.Request) {
	hasOAuth := h.oauthConfig != nil && h.oauthConfig.ClientID != ""

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	tmpl := template.Must(template.New("status-login").Parse(statusLoginTemplate))
	_ = tmpl.Execute(w, struct{ HasOAuth bool }{HasOAuth: hasOAuth})
}

// showUserStatus shows status for a specific authenticated user
func (h *WebHandler) showUserStatus(ctx context.Context, w http.ResponseWriter, username string) {
	type UserInfo struct {
		Username   string
		MaskedName string
		RegResult  *WebhookRegistrationResult
	}

	user := UserInfo{
		Username:   username,
		MaskedName: maskUsername(username),
		RegResult:  nil,
	}

	if h.tokenStore != nil {
		user.RegResult = h.tokenStore.GetRegistrationResult(username)
	}

	// Determine status class and text
	var statusClass, statusText string
	if user.RegResult == nil {
		statusClass, statusText = h.storedRegistrationStatus(ctx, username)
	} else if user.RegResult.InProgress {
		statusClass = "status-pending"
		statusText = "⏳ 正在注册 Webhook..."
	} else if user.RegResult.Success {
		statusClass = "status-success"
		statusText = "✓ " + user.RegResult.Message
	} else if user.RegResult.HasScopeError {
		statusClass = "status-error"
		statusText = "✗ " + user.RegResult.Message
	} else {
		statusClass = "status-warning"
		statusText = "⚠ " + user.RegResult.Message
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	tmpl := template.Must(template.New("status-user").Parse(statusUserTemplate))
	_ = tmpl.Execute(w, struct {
		MaskedName  string
		StatusClass string
		StatusText  string
		Username    string
		Domain      string
		Pending     bool
		Reauthorize bool
	}{user.MaskedName, statusClass, statusText, user.Username, h.domain,
		statusClass == "status-pending", statusClass == "status-warning" || statusClass == "status-error"})
}

// storedRegistrationStatus describes persisted registrations when this process
// has not registered hooks itself, for example after a restart.
func (h *WebHandler) storedRegistrationStatus(ctx context.Context, username string) (class, text string) {
	if h.tokenStore == nil {
		return "status-warning", "⚠ 无法读取 Webhook 注册记录"
	}
	personal, organizations, err := h.tokenStore.RegisteredHookScopes(ctx, username)
	switch {
	case err != nil:
		log.Printf("Failed to read webhook registrations: %v", err)
		return "status-warning", "⚠ 无法读取 Webhook 注册记录，请稍后重试"
	case !personal:
		return "status-warning", "⚠ 未找到用户级 Webhook 注册记录，请重新授权以完成注册"
	case organizations > 0:
		return "status-success", fmt.Sprintf("✓ Webhook 已注册 (用户 + %d 个组织)", organizations)
	default:
		return "status-success", "✓ 用户级 Webhook 已注册"
	}
}

const statusLoginTemplate = `<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Gitea Pages - 状态</title><style>
*{box-sizing:border-box}body{font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",sans-serif;max-width:600px;margin:0 auto;padding:20px;background:#f9fafb;min-height:100vh}.container{background:#fff;border-radius:16px;box-shadow:0 1px 3px #0000001a;overflow:hidden}.header{background:linear-gradient(135deg,#3b82f6,#1d4ed8);color:#fff;padding:40px;text-align:center}.header h1{margin:0;font-size:28px}.content{padding:40px;text-align:center}.icon{font-size:64px}.message{color:#6b7280;margin:20px 0}.btn{display:inline-block;background:#3b82f6;color:#fff;padding:12px 24px;border-radius:8px;text-decoration:none;font-weight:500;margin:10px}.btn:hover{background:#2563eb}.btn-secondary{background:#6b7280}.btn-secondary:hover{background:#4b5563}.error{color:#dc2626}
</style></head><body><div class="container"><div class="header"><h1>📊 Gitea Pages 状态</h1></div><div class="content"><div class="icon">🔐</div><p class="message">尚无可用的后端授权</p>{{if .HasOAuth}}<p><a href="/oauth/start" class="btn">授权 Gitea Pages</a></p>{{else}}<p class="error">OAuth 未配置，请到 <a href="/config">运行配置</a>填写 Gitea 参数</p>{{end}}<p><a href="/" class="btn btn-secondary">返回首页</a></p></div></div></body></html>`

const statusUserTemplate = `<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
{{if .Pending}}<meta http-equiv="refresh" content="3">{{end}}<title>Gitea Pages - 授权状态</title><style>
*{box-sizing:border-box}body{font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",sans-serif;max-width:600px;margin:0 auto;padding:20px;background:#f9fafb;min-height:100vh}.container{background:#fff;border-radius:16px;box-shadow:0 1px 3px #0000001a;overflow:hidden}.header{background:linear-gradient(135deg,#3b82f6,#1d4ed8);color:#fff;padding:40px;text-align:center}.header h1{margin:0;font-size:28px}.content{padding:40px}.user-card,.info-card{background:#f8fafc;border:1px solid #e2e8f0;border-radius:12px;padding:24px;margin:20px 0}.user-card{text-align:center}.user-avatar{width:64px;height:64px;background:linear-gradient(135deg,#3b82f6,#8b5cf6);border-radius:50%;display:flex;align-items:center;justify-content:center;color:#fff;font-size:32px;margin:0 auto 16px}.user-name{font-weight:600;color:#1f2937;font-size:20px}.user-status{font-size:14px;margin-top:8px}.status-success{color:#16a34a}.status-warning{color:#d97706}.status-error{color:#dc2626}.status-pending{color:#6b7280}.info-card h2{color:#1f2937;margin:0 0 16px;font-size:18px}.info-card ul{margin:0;padding-left:20px}.info-card li{color:#4b5563;margin:8px 0;font-size:14px}.info-card code{background:#e5e7eb;padding:2px 6px;border-radius:4px}.actions{text-align:center}.btn{display:inline-block;background:#3b82f6;color:#fff;padding:12px 24px;border-radius:8px;text-decoration:none;font-weight:500;margin:10px}.btn:hover{background:#2563eb}
</style></head><body><div class="container"><div class="header"><h1>📊 您的授权状态</h1></div><div class="content"><div class="user-card"><div class="user-avatar">👤</div><div class="user-name">{{.MaskedName}}</div><div class="user-status {{.StatusClass}}">{{.StatusText}}</div></div><div class="info-card"><h2>🌐 站点地址</h2><ul><li>根目录站点：<code>{{.Username}}.{{.Domain}}</code></li><li>子目录站点：<code>{{.Username}}.{{.Domain}}/repo</code></li></ul></div><div class="info-card"><h2>🚀 部署步骤</h2><ul><li>创建仓库并添加 <code>gh-pages</code> 分支</li><li>推送代码后自动部署</li><li>删除分支后自动移除站点</li></ul></div><div class="actions">{{if .Reauthorize}}<a href="/oauth/start" class="btn">重新授权</a>{{end}}<a href="/" class="btn">← 返回首页</a></div></div></div></body></html>`

// GetUserToken returns a user's token for use in deployments
func (h *WebHandler) GetUserToken(username string) string {
	if h.tokenStore == nil {
		return ""
	}
	token := h.tokenStore.Get(username)
	if token == nil {
		return ""
	}
	return token.AccessToken
}

// GetTokenForRepo returns the token that can access a repository
func (h *WebHandler) GetTokenForRepo(owner string) string {
	return h.GetUserToken(owner)
}

const indexTemplate = `<!DOCTYPE html>
<html>
<head>
    <title>Gitea Pages</title>
    <style>
        * { box-sizing: border-box; }
        body { font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, sans-serif; margin: 0; padding: 0; background: #f9fafb; min-height: 100vh; }
        .container { max-width: 900px; margin: 0 auto; padding: 20px; }
        .hero { background: linear-gradient(135deg, #3b82f6 0%, #1d4ed8 100%); color: white; border-radius: 16px; padding: 60px 40px; text-align: center; margin-bottom: 32px; }
        .hero h1 { margin: 0 0 12px 0; font-size: 36px; }
        .hero .subtitle { margin: 0; opacity: 0.9; font-size: 18px; }
        .hero-buttons { margin-top: 32px; }
        .btn { display: inline-block; background: white; color: #3b82f6; padding: 14px 28px; border-radius: 8px; text-decoration: none; font-weight: 600; margin: 0 8px; transition: transform 0.2s, box-shadow 0.2s; }
        .btn:hover { transform: translateY(-2px); box-shadow: 0 4px 12px rgba(0,0,0,0.15); }
        .btn-outline { background: transparent; border: 2px solid white; color: white; }
        .btn-outline:hover { background: rgba(255,255,255,0.1); }
        .features { display: grid; grid-template-columns: repeat(auto-fit, minmax(250px, 1fr)); gap: 20px; margin: 32px 0; }
        .feature { background: white; border-radius: 12px; padding: 32px 24px; text-align: center; box-shadow: 0 1px 3px rgba(0,0,0,0.1); transition: transform 0.2s; }
        .feature:hover { transform: translateY(-4px); }
        .feature-icon { font-size: 48px; margin-bottom: 16px; }
        .feature h3 { color: #1f2937; margin: 0 0 8px 0; font-size: 18px; }
        .feature p { color: #6b7280; font-size: 14px; margin: 0; line-height: 1.6; }
        .card { background: white; border-radius: 16px; padding: 32px; margin: 24px 0; box-shadow: 0 1px 3px rgba(0,0,0,0.1); }
        .card h2 { color: #1f2937; margin: 0 0 20px 0; font-size: 20px; display: flex; align-items: center; gap: 8px; }
        .steps { margin: 0; padding: 0; list-style: none; }
        .steps li { display: flex; align-items: flex-start; margin: 16px 0; }
        .step-number { width: 32px; height: 32px; background: #3b82f6; color: white; border-radius: 50%; display: flex; align-items: center; justify-content: center; font-weight: bold; font-size: 14px; flex-shrink: 0; margin-right: 16px; }
        .step-content { flex: 1; padding-top: 4px; }
        .step-content strong { color: #1f2937; }
        .step-content p { color: #6b7280; margin: 4px 0 0 0; font-size: 14px; }
        .info-grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(300px, 1fr)); gap: 20px; margin: 20px 0; }
        .info-box { background: #f8fafc; border: 1px solid #e2e8f0; border-radius: 12px; padding: 20px; }
        .info-box h3 { color: #1f2937; margin: 0 0 12px 0; font-size: 16px; }
        .info-box code { display: block; background: #1f2937; color: #f9fafb; padding: 16px; border-radius: 8px; font-size: 13px; overflow-x: auto; white-space: pre; }
        .info-box ul { margin: 0; padding-left: 20px; }
        .info-box li { color: #4b5563; margin: 8px 0; font-size: 14px; }
        .footer { text-align: center; padding: 40px 20px; color: #6b7280; font-size: 14px; }
        .footer a { color: #3b82f6; text-decoration: none; }
    </style>
</head>
<body>
    <div class="container">
        <div class="hero">
            <h1>🚀 Gitea Pages</h1>
            <p class="subtitle">配置 Gitea 后，持续接收 Webhook 并发布 gh-pages 静态站点</p>
            <div class="hero-buttons">
                {{if and .HasOAuth (not .HasGrant)}}
                <a href="/oauth/start" class="btn">授权 Gitea Pages</a>
                {{end}}
                {{if .HasGrant}}
                <a href="/status" class="btn btn-outline">查看状态</a>
                {{end}}
                <a href="/sites" class="btn btn-outline">已部署站点</a>
                <a href="/config" class="btn btn-outline">运行配置</a>
            </div>
        </div>

        <div class="features">
            <div class="feature">
                <div class="feature-icon">⚙️</div>
                <h3>页面管理运行配置</h3>
                <p>首次启动可先打开配置页填写 Gitea 参数；保存草稿并手动重载后生效。</p>
            </div>
            <div class="feature">
                <div class="feature-icon">🔒</div>
                <h3>后端保存授权</h3>
                <p>首次授权后由后端保存令牌并定时续期，日常部署不依赖浏览器保持登录。</p>
            </div>
            <div class="feature">
                <div class="feature-icon">📋</div>
                <h3>站点与版本清单</h3>
                <p>查看已部署 commit、部署时间和该 commit 的提交时间，核对站点当前版本。</p>
            </div>
        </div>

        <div class="card">
            <h2>📋 使用流程</h2>
            <ol class="steps">
                <li>
                    <span class="step-number">1</span>
                    <div class="step-content">
                        <strong>配置 Gitea 目标</strong>
                        <p>在运行配置页填写 API 地址及 OAuth 客户端信息，保存后手动重载。入口访问限制由运维配置。</p>
                    </div>
                </li>
                <li>
                    <span class="step-number">2</span>
                    <div class="step-content">
                        <strong>完成一次 OAuth 授权</strong>
                        <p>后端保存授权并自动续期，同时注册相应范围的 Webhook；已有授权时无需重复操作。</p>
                    </div>
                </li>
                <li>
                    <span class="step-number">3</span>
                    <div class="step-content">
                        <strong>推送并查看部署</strong>
                        <p>向仓库的 gh-pages 分支推送静态文件，Webhook 触发发布；在已部署站点页查看版本和时间。</p>
                    </div>
                </li>
            </ol>
        </div>

        <div class="card">
            <h2>📁 站点地址规则</h2>
            <div class="info-grid">
                <div class="info-box">
                    <h3>🌐 根目录站点</h3>
                    <code>仓库名: username.{{.Domain}}
访问: https://username.{{.Domain}}/</code>
                </div>
                <div class="info-box">
                    <h3>📂 子目录站点</h3>
                    <code>仓库名: 任意名称 (如 my-blog)
访问: https://username.{{.Domain}}/my-blog/</code>
                </div>
            </div>
        </div>

        <div class="card">
            <h2>💡 推送示例</h2>
            <div class="info-box">
                <code># 从 Gitea 克隆根目录站点仓库
git clone &lt;Gitea 仓库 HTTPS 地址&gt; myname.{{.Domain}}
cd myname.{{.Domain}}
git switch --orphan gh-pages
echo "&lt;html&gt;&lt;body&gt;Hello!&lt;/body&gt;&lt;/html&gt;" > index.html
git add . && git commit -m "init"
git push -u origin gh-pages

# 访问 https://myname.{{.Domain}}/</code>
            </div>
        </div>

        <div class="footer">
            <p>Gitea Pages · 后端持续授权 · <a href="/status">系统状态</a></p>
        </div>
    </div>
</body>
</html>`
