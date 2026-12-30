package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"time"
)

// scanUser resolves the identity used by the inventory and the scan. Without a
// browser session the operator-gated control host uses the saved grant, whose
// form token is bound to that user instead of to a cookie.
func (h *WebHandler) scanUser(r *http.Request) (username, csrf string) {
	cookie, _ := r.Cookie(sessionCookieName)
	if username = ValidateSession(cookie, h.secret); username != "" {
		return username, h.scanCSRF(cookie)
	}
	if username = h.storedControlUser(); username == "" || h.secret == "" {
		return username, ""
	}
	mac := hmac.New(sha256.New, []byte(h.secret))
	_, _ = mac.Write([]byte("gitea-pages/full-scan/saved-grant/v1:" + username))
	return username, hex.EncodeToString(mac.Sum(nil))
}

func (h *WebHandler) scanCSRF(cookie *http.Cookie) string {
	if cookie == nil || h.secret == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(h.secret))
	_, _ = mac.Write([]byte("gitea-pages/full-scan/v1:" + cookie.Value))
	return hex.EncodeToString(mac.Sum(nil))
}

// HandleScan is deliberately instance-admin-only. Neither request parameters
// nor the administrator's token select the credentials used for deployments.
func (h *WebHandler) HandleScan(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	username, csrf := h.scanUser(r)
	if username == "" || h.tokenStore == nil {
		log.Printf("Full scan %s rejected: no usable saved authorization", r.Method)
		http.Error(w, "尚无可用的后端授权，请先在首页完成授权", http.StatusUnauthorized)
		return
	}
	if h.scanner == nil || h.oauthConfig == nil {
		log.Printf("Full scan %s rejected: scanner is not configured", r.Method)
		http.Error(w, "扫描服务未配置", http.StatusServiceUnavailable)
		return
	}
	token := h.tokenStore.Get(username)
	if token == nil || token.AccessToken == "" || (!token.ExpiresAt.IsZero() && !token.ExpiresAt.After(time.Now())) {
		log.Printf("Full scan %s rejected: authorization for %q is missing or expired", r.Method, username)
		http.Error(w, "请重新授权", http.StatusUnauthorized)
		return
	}
	admin, err := NewGiteaClient(h.oauthConfig.APIURL, token.AccessToken).IsAdministrator(r.Context(), username)
	if err != nil {
		log.Printf("Full scan %s rejected: cannot verify administrator %q: %v", r.Method, username, err)
		http.Error(w, "无法核验管理员权限，请稍后重试", http.StatusServiceUnavailable)
		return
	}
	if !admin {
		log.Printf("Full scan %s rejected: %q is not a Gitea administrator", r.Method, username)
		http.Error(w, "全量扫描仅限 Gitea 管理员", http.StatusForbidden)
		return
	}
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		if r.ParseForm() != nil || csrf == "" || !hmac.Equal([]byte(r.PostForm.Get("csrf")), []byte(csrf)) {
			log.Printf("Full scan %s rejected: invalid form token for %q", r.Method, username)
			http.Error(w, "页面验证已失效，请刷新后重试", http.StatusForbidden)
			return
		}
		if !h.scanner.Start() {
			log.Printf("Full scan %s rejected: a scan is already running", r.Method)
			http.Error(w, "已有全量扫描正在运行，请返回清单查看进度", http.StatusConflict)
			return
		}
		log.Printf("Full scan requested by %q", username)
		http.Redirect(w, r, "/sites", http.StatusSeeOther)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(h.scanner.Snapshot())
}
