package main

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"strconv"
	"sync"
	"time"
)

// 自动审批：轮询我的待审批，按提交时间+随机5~20分钟延迟通过后自动同意

type ApproveJob struct {
	ApproveID   string `json:"approve_id"`   // 工单 id
	OrderType   string `json:"order_type"`   // 工单类型
	TaskId      string `json:"task_id"`      // 任务 id
	ApproveType string `json:"approve_type"` // 审批类型
	Title       string `json:"title"`
	AccountID   string `json:"account_id"`
	SubmitTime  int64  `json:"submit_time"`  // 提交时间(Unix秒)，0表示未知
	ApproveAt   int64  `json:"approve_at"`   // 计划通过时间(Unix秒)
	Status      string `json:"status"`       // pending / done / failed
	Msg         string `json:"msg"`
	RetryCount  int    `json:"retry_count"`  // 通过失败次数，多了放弃（绝不点拒绝）
}

var approveMu sync.Mutex
var approveJobs = map[string]*ApproveJob{} // key: accountID|approveID
var approveLogs []string

// 审批守护独立运行，不依赖自动打卡开关（程序生命周期常驻）
var approveStopCh = make(chan struct{})

func startApproveLoop() {
	safeGo("approveLoop", func() { approveLoop(approveStopCh) })
}

func aprLogf(format string, args ...interface{}) {
	msg := fmt.Sprintf(format, args...)
	ts := time.Now().Format("15:04:05")
	approveMu.Lock()
	approveLogs = append(approveLogs, "["+ts+"] "+msg)
	if len(approveLogs) > 200 {
		approveLogs = approveLogs[len(approveLogs)-200:]
	}
	approveMu.Unlock()
}

// 尝试从审批记录里提取提交时间（兼容多个可能的字段名）
func extractSubmitTime(m map[string]interface{}) int64 {
	keys := []string{"createTime", "applyTime", "createDate", "submitTime", "applyDate", "time", "create_time", "apply_time"}
	for _, k := range keys {
		v, ok := m[k]
		if !ok || v == nil {
			continue
		}
		if ts := parseApproveTime(v); ts > 0 {
			return ts
		}
	}
	return 0
}

func parseApproveTime(v interface{}) int64 {
	switch x := v.(type) {
	case float64:
		// 秒或毫秒
		if x > 1e12 {
			return int64(x / 1000)
		}
		if x > 1e9 {
			return int64(x)
		}
	case json.Number:
		f, _ := x.Float64()
		return parseApproveTime(f)
	case string:
		if x == "" {
			return 0
		}
		// 纯数字时间戳
		if f, err := strconv.ParseFloat(x, 64); err == nil {
			return parseApproveTime(f)
		}
		// 常见时间字符串
		for _, layout := range []string{
			"2006-01-02 15:04:05", "2006-01-02T15:04:05", "2006-01-02T15:04:05Z07:00",
			"2006/01/02 15:04:05", "2006-01-02",
		} {
			if t, err := time.ParseInLocation(layout, x, time.Local); err == nil {
				return t.Unix()
			}
		}
	}
	return 0
}

// 审批时段：只在 09:00~23:00 内扫描和通过
const approveHourStart = 9
const approveHourEnd = 23

func inApproveWindow(t time.Time) bool {
	h := t.Hour()
	return h >= approveHourStart && h < approveHourEnd
}

// 审批主循环：每天 10:00 和 20:00 各扫描一次；已排队审批每分钟检查到点通过（限9-23点）
func approveLoop(stop <-chan struct{}) {
	aprLogf("=== 自动审批守护启动（每日 %d:00 / %d:00 扫描，%d:00-%d:00 生效）===", 10, 20, approveHourStart, approveHourEnd)
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	lastScan := "" // 记录上次扫描的 "日期-时段"，避免重复
	for {
		select {
		case <-stop:
			aprLogf("=== 自动审批守护已停止 ===")
			return
		case <-ticker.C:
			// 总开关关闭时不扫描也不通过
			acctMu.Lock()
			masterOn := store.ApproveEnabled
			acctMu.Unlock()
			if !masterOn {
				continue
			}
			now := time.Now()
			if !inApproveWindow(now) {
				continue // 窗口外既不扫描也不通过
			}
			// 命中 10:00 或 20:00 那一分钟，且该时段当天未扫过
			slot := ""
			if now.Hour() == 10 && now.Minute() < 2 {
				slot = "10"
			} else if now.Hour() == 20 && now.Minute() < 2 {
				slot = "20"
			}
			if slot != "" {
				key := now.Format("2006-01-02") + "-" + slot
				if key != lastScan {
					lastScan = key
					aprLogf("[审批] 每日扫描 %d:00 开始", now.Hour())
					scanApprovals()
				}
			}
			processApprovals() // 到点通过（窗口内）
		}
	}
}

// 扫描所有启用审批的账号的待审批
func scanApprovals() {
	acctMu.Lock()
	type acct struct{ id, label, token string }
	accts := []acct{}
	for _, a := range store.Accounts {
		if a.ApproveEnabled && a.Config.Token != "" {
			accts = append(accts, acct{a.ID, a.Label, a.Config.Token})
		}
	}
	acctMu.Unlock()

	for _, a := range accts {
		// 待审批列表：supplyOrder/page/0（"待我审批"），tab 放 data + extra
		resp, err := smbRequest("/user/api/supplyOrder/page/0", "GET",
			map[string]interface{}{"page": 1, "pageSize": 50, "tab": 0, "keyWord": ""},
			map[string]string{"tab": "0"}, a.token)
		if err != nil {
			aprLogf("[%s] 扫描失败: %v", a.label, err)
			continue
		}
		if resp.Code != 1 {
			aprLogf("[%s] 扫描返回 code=%v msg=%v", a.label, resp.Code, resp.Message)
			continue
		}
		records := extractApproveRecords(resp.Payload)
		if len(records) == 0 {
			continue
		}
		for _, rec := range records {
			// 工单 id（batchTask 里可能是 id 或 recordId）
			approveID := fmt.Sprint(rec["id"])
			if approveID == "" || approveID == "<nil>" {
				approveID = fmt.Sprint(rec["recordId"])
			}
			if approveID == "" || approveID == "<nil>" {
				continue
			}
			key := a.id + "|" + approveID
			approveMu.Lock()
			if _, exists := approveJobs[key]; exists {
				approveMu.Unlock()
				continue // 已入队，跳过
			}
			approveMu.Unlock()

			val := func(k string) string {
				if v, ok := rec[k]; ok && v != nil {
					return fmt.Sprint(v)
				}
				return ""
			}
			orderType := val("orderType")
			taskId := val("taskId")
			approveType := val("approveType")
			title := val("title")
			submit := extractSubmitTime(rec)
			// 计划通过 = 提交时间 + 随机5~20分钟；提交时间未知则从现在起算
			base := submit
			if base <= 0 {
				base = time.Now().Unix()
			}
			delay := 300 + rand.Intn(901) // 300~1200 秒 = 5~20 分钟
			approveAt := base + int64(delay)
			job := &ApproveJob{
				ApproveID: approveID, OrderType: orderType, TaskId: taskId,
				ApproveType: approveType, Title: title,
				AccountID: a.id, SubmitTime: submit, ApproveAt: approveAt, Status: "pending",
			}
			approveMu.Lock()
			approveJobs[key] = job
			approveMu.Unlock()
			aprLogf("[%s] 发现待审批「%s」，计划 %s 通过", a.label, title,
				time.Unix(approveAt, 0).Format("15:04:05"))
			saveRuntimeState()
		}
	}
}

// 从 payload 提取审批记录数组（兼容: 直接数组 / data数组 / data.records / records）
func extractApproveRecords(payload interface{}) []map[string]interface{} {
	out := []map[string]interface{}{}
	var records []interface{}

	switch v := payload.(type) {
	case []interface{}:
		records = v
	case map[string]interface{}:
		// data 可能是数组（batchTask 实际返回）
		if arr, ok := v["data"].([]interface{}); ok {
			records = arr
		} else if d, ok := v["data"].(map[string]interface{}); ok {
			if r, ok := d["records"].([]interface{}); ok {
				records = r
			}
		}
		if records == nil {
			if r, ok := v["records"].([]interface{}); ok {
				records = r
			}
		}
		if records == nil {
			if c, ok := v["content"].([]interface{}); ok {
				records = c
			}
		}
	}
	for _, item := range records {
		if rm, ok := item.(map[string]interface{}); ok {
			out = append(out, rm)
		}
	}
	return out
}

// 处理到点的审批
func processApprovals() {
	now := time.Now().Unix()
	approveMu.Lock()
	todo := []*ApproveJob{}
	for _, j := range approveJobs {
		if j.Status == "pending" && now >= j.ApproveAt {
			todo = append(todo, j)
		}
	}
	approveMu.Unlock()

	for _, j := range todo {
		acctMu.Lock()
		var token, label string
		for _, a := range store.Accounts {
			if a.ID == j.AccountID {
				token = a.Config.Token
				label = a.Label
				break
			}
		}
		acctMu.Unlock()
		if token == "" {
			approveMu.Lock()
			j.Status = "failed"
			j.Msg = "无token"
			approveMu.Unlock()
			continue
		}
		// 补卡/工单审批通过（App repairClockIn Approval.save 的结构）
		// orderData: {id, orderType, taskId} + {opinion, orderInfo, approveType, isPass:1}
		approveType := j.ApproveType
		if approveType == "" {
			approveType = "0" // 补卡审批单 approveType 实际为 0
		}
		params := map[string]interface{}{
			"id":          j.ApproveID,
			"orderType":   j.OrderType,
			"taskId":      j.TaskId,
			"isPass":      1,
			"opinion":     "同意",
			"orderInfo":   map[string]interface{}{},
			"approveType": approveType,
		}
		resp, err := smbRequest("/user/api/safeServiceOrder/approve", "POST", params, nil, token)
		if err != nil {
			// 失败不点拒绝：保留 pending 重试，超过上限才本地放弃
			approveMu.Lock()
			j.RetryCount++
			if j.RetryCount >= 10 {
				j.Status = "failed"
				j.Msg = "多次失败已放弃(未拒绝): " + err.Error()
				aprLogf("[%s] 审批「%s」多次失败，本地放弃（未点拒绝）", label, j.Title)
			} else {
				j.Msg = "重试中: " + err.Error()
				j.ApproveAt = time.Now().Unix() + 60
			}
			approveMu.Unlock()
			if j.Status != "failed" {
				aprLogf("[%s] 审批「%s」失败，稍后重试: %v", label, j.Title, err)
			}
			continue
		}
		if resp.Code == 1 {
			approveMu.Lock()
			j.Status = "done"
			j.Msg = "已通过"
			approveMu.Unlock()
			aprLogf("[✓] %s 审批「%s」已通过", label, j.Title)
			sendFeishu("✅ 自动审批通过", "账号："+label+"\n审批："+j.Title+"\n类型："+j.ApproveType+"\n时间："+time.Now().Format("2006-01-02 15:04:05"))
		} else {
			// 只点通过、绝不拒绝。失败保留 pending 重试，超过上限本地放弃
			approveMu.Lock()
			j.RetryCount++
			if j.RetryCount >= 10 {
				j.Status = "failed"
				j.Msg = fmt.Sprintf("多次失败已放弃(未拒绝) code=%v %v", resp.Code, resp.Message)
				aprLogf("[%s] 审批「%s」多次失败，本地放弃（未点拒绝）", label, j.Title)
			} else {
				j.Msg = fmt.Sprintf("重试中 code=%v %v", resp.Code, resp.Message)
				j.ApproveAt = time.Now().Unix() + 300
			}
			approveMu.Unlock()
			if j.Status != "failed" {
				aprLogf("[%s] 审批「%s」未通过 code=%v msg=%v，将重试", label, j.Title, resp.Code, resp.Message)
			}
		}
	}
	saveRuntimeState()
}

// 供 status 接口返回
func approveStatus() map[string]interface{} {
	approveMu.Lock()
	defer approveMu.Unlock()
	jobs := []ApproveJob{}
	for _, j := range approveJobs {
		jobs = append(jobs, *j)
	}
	logs := append([]string{}, approveLogs...)
	return map[string]interface{}{"jobs": jobs, "logs": logs}
}

// 已办审批记录（来源：supplyOrder/page/1，即"我已完成"）
type DoneApprove struct {
	AccountID  string `json:"account_id"`
	Account    string `json:"account"`
	Who        string `json:"who"`
	Title      string `json:"title"`
	CreateTime string `json:"create_time"`
	StatusName string `json:"status_name"`
}

func approveDoneRecords() []DoneApprove {
	out := []DoneApprove{}
	acctMu.Lock()
	type acct struct{ id, label, token string }
	accts := []acct{}
	for _, a := range store.Accounts {
		if a.ApproveEnabled && a.Config.Token != "" {
			accts = append(accts, acct{a.ID, a.Label, a.Config.Token})
		}
	}
	acctMu.Unlock()

	for _, a := range accts {
		totalPages := 1
		for page := 1; page <= totalPages && page <= 20; page++ { // 翻完所有页，上限20页
			// 分页参数必须放 URL query(extra)，跟 App 一致；放 data 会被忽略
			data := map[string]interface{}{"tab": 1, "keyWord": ""}
			extra := map[string]string{"page": fmt.Sprint(page), "pageSize": "50", "tab": "1", "keyWord": ""}
			resp, err := smbRequest("/user/api/supplyOrder/page/1", "GET", data, extra, a.token)
			if err != nil || resp.Code != 1 {
				break
			}
			// 读取总页数
			if m, ok := resp.Payload.(map[string]interface{}); ok {
				if tp, ok := m["totalPages"]; ok && tp != nil {
					if n, e := strconv.Atoi(fmt.Sprint(tp)); e == nil && n > 0 {
						totalPages = n
					}
				}
			}
			recs := extractApproveRecords(resp.Payload)
			if len(recs) == 0 {
				break
			}
			for _, rec := range recs {
				val := func(k string) string {
					if v, ok := rec[k]; ok && v != nil {
						return fmt.Sprint(v)
					}
					return ""
				}
				// 只看审批人视角的"我已完成"(status=4)，过滤掉自己发起被通过的(status=1)
				statusName := val("statusName")
				if val("status") != "4" && statusName != "我已完成" {
					continue
				}
				out = append(out, DoneApprove{
					AccountID: a.id, Account: a.label,
					Who: val("chineseName"), Title: val("title"),
					CreateTime: val("createTime"), StatusName: statusName,
				})
			}
		}
	}
	return out
}
