package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

// 飞书自定义机器人通知
var feishuClient = &http.Client{Timeout: 10 * time.Second}

// genFeishuSign 生成飞书签名
// 官方算法: stringToSign = timestamp + "\n" + secret
//           sign = base64(HMAC-SHA256(key=stringToSign, data=""))
func genFeishuSign(secret string) (string, string) {
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	if secret == "" {
		return ts, ""
	}
	stringToSign := ts + "\n" + secret
	h := hmac.New(sha256.New, []byte(stringToSign))
	h.Write([]byte(""))
	sign := base64.StdEncoding.EncodeToString(h.Sum(nil))
	return ts, sign
}

// sendFeishuTo 直接向指定 webhook 发送，返回 (是否成功, 错误说明)
func sendFeishuTo(webhook, secret, title, text string) (bool, string) {
	if webhook == "" {
		return false, "webhook 为空"
	}
	body := map[string]interface{}{
		"msg_type": "text",
		"content": map[string]string{
			"text": title + "\n" + text,
		},
	}
	// 加签
	if secret != "" {
		ts, sign := genFeishuSign(secret)
		body["timestamp"] = ts
		body["sign"] = sign
	}
	data, _ := json.Marshal(body)
	req, err := http.NewRequest("POST", webhook, bytes.NewReader(data))
	if err != nil {
		return false, err.Error()
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := feishuClient.Do(req)
	if err != nil {
		return false, err.Error()
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return false, fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	// 飞书成功时返回 {"StatusCode":0,"StatusMessage":"success"} 或 {"code":0}
	var rj map[string]interface{}
	if json.Unmarshal(respBody, &rj) == nil {
		if code, ok := rj["StatusCode"]; ok {
			if fmt.Sprint(code) != "0" {
				return false, fmt.Sprint(rj["StatusMessage"])
			}
		} else if code, ok := rj["code"]; ok {
			if fmt.Sprint(code) != "0" {
				return false, fmt.Sprint(rj["msg"])
			}
		}
	}
	return true, ""
}

// sendFeishu 读取配置发送消息（打卡时调用）
func sendFeishu(title, text string) {
	acctMu.Lock()
	webhook := store.FeishuWebhook
	secret := store.FeishuSecret
	enabled := store.FeishuNotify
	acctMu.Unlock()
	if !enabled || webhook == "" {
		return
	}
	sendFeishuTo(webhook, secret, title, text)
}
