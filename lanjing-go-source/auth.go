package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Web 访问认证：密码存 config.json 的 auth_password（默认 admin）
const AUTH_COOKIE = "lj_auth"
const DEFAULT_PASSWORD = "admin"

const AUTH_TTL = 24 * time.Hour // 登录有效期 1 天

// authPassword 用密码本身作为 HMAC key —— 改密码后旧 token 自动失效
func authPassword() string {
	acctMu.Lock()
	defer acctMu.Unlock()
	p := store.AuthPassword
	if p == "" {
		return DEFAULT_PASSWORD
	}
	return p
}

// authToken 生成带时间戳的 token: base64(时间戳.签名)
// 签名 = HMAC-SHA256(key=密码, data=时间戳)，改密码或超时都会失效
func authToken() string {
	return authTokenAt(time.Now().Unix())
}

func authTokenAt(ts int64) string {
	key := []byte(authPassword())
	h := hmac.New(sha256.New, key)
	h.Write([]byte(strconv.FormatInt(ts, 10)))
	sig := base64.RawURLEncoding.EncodeToString(h.Sum(nil))
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(ts, 10) + "." + sig))
}

// validAuth 校验 cookie：签名正确 + 未过期 + 非未来时间
func validAuth(r *http.Request) bool {
	c, err := r.Cookie(AUTH_COOKIE)
	if err != nil {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(c.Value)
	if err != nil {
		return false
	}
	parts := strings.SplitN(string(raw), ".", 2)
	if len(parts) != 2 {
		return false
	}
	ts, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return false
	}
	now := time.Now().Unix()
	if ts > now+60 || now-ts > int64(AUTH_TTL/time.Second) {
		return false // 未来时间(容差60秒) 或 超过1天
	}
	// 重算签名（用该时间戳，而非当前时间）
	key := []byte(authPassword())
	h := hmac.New(sha256.New, key)
	h.Write([]byte(parts[0]))
	want := base64.RawURLEncoding.EncodeToString(h.Sum(nil))
	return hmac.Equal([]byte(parts[1]), []byte(want))
}

// globalAuth 全局认证中间件：首页和登录接口放行（首页内含登录层），
// 所有 /api/ 数据接口要求登录，防止未授权访问数据。
func globalAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 首页和登录接口放行：首页本身不含数据，登录层在前端处理
		if r.URL.Path == "/" || r.URL.Path == "/auth/login" || validAuth(r) {
			next.ServeHTTP(w, r)
			return
		}
		// 其余 API 返回 401 JSON
		if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/auth/") {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"ok":false,"unauthorized":true,"error":"未授权"}`)
		} else {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
		}
	})
}

func handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Password string `json:"password"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	if subtleCompare(req.Password, authPassword()) {
		http.SetCookie(w, &http.Cookie{
			Name: AUTH_COOKIE, Value: authToken(),
			Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode,
			Expires: time.Now().Add(AUTH_TTL),
		})
		writeJSON(w, map[string]interface{}{"ok": true})
	} else {
		writeJSON(w, map[string]interface{}{"ok": false, "error": "密码错误"})
	}
}

func handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: AUTH_COOKIE, Value: "", Path: "/", MaxAge: -1})
	writeJSON(w, map[string]interface{}{"ok": true})
}

// 修改 Web 访问密码（需已登录）
func handleAuthPassword(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Old     string `json:"old"`
		NewPass string `json:"new_password"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	if !subtleCompare(req.Old, authPassword()) {
		writeJSON(w, map[string]interface{}{"ok": false, "error": "原密码错误"})
		return
	}
	if strings.TrimSpace(req.NewPass) == "" {
		writeJSON(w, map[string]interface{}{"ok": false, "error": "新密码不能为空"})
		return
	}
	acctMu.Lock()
	store.AuthPassword = req.NewPass
	saveAccountsLocked()
	acctMu.Unlock()
	// 改密码后旧 cookie 失效，重新签发新 cookie
	http.SetCookie(w, &http.Cookie{
		Name: AUTH_COOKIE, Value: authToken(), Path: "/", HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Expires: time.Now().Add(AUTH_TTL),
	})
	writeJSON(w, map[string]interface{}{"ok": true})
}

// subtleCompare 恒定时间比较（避免时序侧信道）
func subtleCompare(a, b string) bool {
	return hmac.Equal([]byte(a), []byte(b))
}
