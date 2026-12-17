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
	"sync"
	"time"
)

// 飞书自定义机器人通知
var feishuClient = &http.Client{Timeout: 10 * time.Second}

// 项目ID→名称缓存（handleProjects 拉取项目时填充，飞书通知里显示项目名）
var projectNameMu sync.RWMutex
var projectNames = map[string]string{}

func rememberProjects(projects []map[string]string) {
	projectNameMu.Lock()
	defer projectNameMu.Unlock()
	for _, p := range projects {
		if p["id"] != "" && p["name"] != "" {
			projectNames[p["id"]] = p["name"]
		}
	}
}

// projectNameOf 返回项目名，未缓存则回退为项目ID（空则返回空）
func projectNameOf(id string) string {
	if id == "" {
		return ""
	}
	projectNameMu.RLock()
	name := projectNames[id]
	projectNameMu.RUnlock()
	if name != "" {
		return name
	}
	return id
}

// projectLine 生成通知里的项目行（日常打卡返回空字符串）
// 优先用配置里存的 project_name，没有再查内存缓存，最后回退项目ID
func projectLine(c Config) string {
	if c.Default.AttendanceType != 1 || c.Default.ProjectID == "" {
		return ""
	}
	name := c.Default.ProjectName
	if name == "" {
		name = projectNameOf(c.Default.ProjectID)
	}
	return "项目：" + name + "\n"
}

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
